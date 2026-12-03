package processors

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bilirec/bilirec/pkg/coordinator"
	"github.com/bilirec/bilirec/pkg/filecache"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/pool"
	"github.com/bilirec/bilirec/pkg/rw"
	"github.com/bilirec/bilirec/utils"
)

const (
	// defaultSlowFlushWarnThreshold warns when buffered flush takes too long.
	// 3s is more suitable for microSD cards under concurrent I/O pressure.
	defaultSlowFlushWarnThreshold = 3 * time.Second

	// slowSyncWarnThreshold warns when fsync or cold-cache release takes too long.
	// For microSD: warns if fsync > 1200ms (card is struggling).
	// For HDD: consider lowering to 200ms (HDDs should sync very fast).
	slowSyncWarnThreshold = 1200 * time.Millisecond

	// Default number of data chunks that can be queued before Process blocks.
	defaultChanBufferSize = 256

	// defaultFlushPeriod controls how often buffered data is flushed to the OS.
	// 15s reduces flush frequency to lower SD card wear.
	defaultFlushPeriod = 15 * time.Second

	defaultSkipSmallFlushThreshold = 1 * 1024 * 1024 // 1MB
	// maxPendingBytesBeforeDrop avoids unbounded in-memory growth when the output
	// file cannot be created for a long time (e.g., permission/disk/path issues).
	// Once pending buffered bytes exceed this hard limit, buffered chunks are dropped.
	maxPendingBytesBeforeDrop = 100 * 1024 * 1024 // 100MB
	// createFileFailureLogInterval limits warning frequency when file creation keeps failing.
	createFileFailureLogInterval = 5 * time.Second

	// enqueueWaitMinReportBytes is the minimum estimated backlog (chunk size ×
	// channel capacity) before an enqueue wait is reported. Low-bitrate reads are
	// often a few KB, so filling all channel slots only queues a few hundred KB;
	// the first os.Create or Flush at recording start must not be reported as the
	// disk falling behind the stream bitrate.
	enqueueWaitMinReportBytes = 1 << 20
)

// ErrPendingOverflow is returned when deferred file creation fails and pending
// data exceeded maxPendingBytesBeforeDrop; the segment is abandoned for recovery.
var ErrPendingOverflow = errors.New("待写数据超过上限且文件尚未创建，放弃本段")

type writerFatalErr struct{ err error }

type tryLocker interface {
	sync.Locker
	TryLock() bool
}

// noOpLocker is a dummy locker that does nothing. Used when sequential write is disabled.
type noOpLocker struct{}

func (n *noOpLocker) Lock()         {}
func (n *noOpLocker) Unlock()       {}
func (n *noOpLocker) TryLock() bool { return true }

type periodicIOMode int

const (
	periodicIODisabled periodicIOMode = iota
	periodicIOFsync
	periodicIOColdRelease
)

type BufferedStreamWriterProcessor struct {
	file                       atomic.Pointer[os.File]
	path                       string
	bufferSize                 int
	chanBufferSize             int
	syncPeriod                 time.Duration
	coldCacheReleasePeriod     time.Duration
	flushPeriod                time.Duration
	skipSmallFlushThreshold    int
	skipSmallFlushThresholdSet bool
	dropFilePageCache          bool
	sequentialWrite            bool
	writer                     *rw.FlushLockedBufferedWriter
	logger                     logger.Logger
	locker                     tryLocker

	dataCh          chan []byte
	stopCh          chan struct{} // Signal to stop periodicIOWorker
	wait            sync.WaitGroup
	bytesWritten    atomic.Int64
	releasedThrough int64

	onBytesWritten func(n int)
	onFlush        func(FlushEvent)
	onSync         func(SyncEvent)
	onEnqueueWait  func(EnqueueWaitEvent)
	// bufferedBytes mirrors writer.Buffered() for cross-goroutine reads (e.g. periodic ready).
	bufferedBytes atomic.Int64

	// bytesPool is used to reduce allocations when copying incoming data.
	// When nil, fallback to direct allocation via make().
	bytesPool     pool.SizedBytesPool
	pendingChunks [][]byte
	pendingBytes  int

	lastCreateFileFailureLog time.Time
	suppressedCreateFailures int

	periodicSignalCh      <-chan struct{}
	periodicUnregister    func()
	minPeriodicFlushBytes int

	fatal atomic.Pointer[writerFatalErr]
}

// livePeriodicRoundRobin serializes periodic work across live writers when SEQUENTIAL_WRITE is on.
var livePeriodicRoundRobin = coordinator.NewRoundRobin(defaultFlushPeriod)

// globalMu is used to serialize flushes/syncs across multiple instances when sequentialWrite is enabled.
// in MicroSD card scenarios, concurrent flushes can cause significant performance degradation,
// so this global lock ensures that only one flush/write operation happens at a time across all BufferedStreamWriterProcessor instances.
var globalMu sync.Mutex

type BufferedStreamWriterOptions = func(*BufferedStreamWriterProcessor)

type FlushEvent struct {
	Duration time.Duration
	Kind     rw.FlushSyncKind
}

type SyncEvent struct {
	Duration time.Duration
	Kind     rw.FlushSyncKind
}

type EnqueueWaitEvent struct {
	Duration time.Duration
	Bytes    int
}

func NewBufferedStreamWriter(path string, opts ...BufferedStreamWriterOptions) *pipeline.ProcessorInfo[[]byte] {
	processor := &BufferedStreamWriterProcessor{
		path:                    path,
		bufferSize:              1 * 1024 * 1024, // default 1MB
		chanBufferSize:          defaultChanBufferSize,
		syncPeriod:              45 * time.Second,
		flushPeriod:             defaultFlushPeriod,
		skipSmallFlushThreshold: defaultSkipSmallFlushThreshold,
		sequentialWrite:         false,
	}
	processor.applyOptions(opts...)
	if !processor.skipSmallFlushThresholdSet && processor.skipSmallFlushThreshold <= 0 {
		processor.skipSmallFlushThreshold = defaultSkipSmallFlushThreshold
	}
	if processor.bytesPool == nil {
		processor.bytesPool = pool.NewBucketedBytesPool(defaultChanBufferSize * 1024)
	}
	if processor.minPeriodicFlushBytes <= 0 {
		processor.minPeriodicFlushBytes = max(processor.bufferSize/4, 64*1024)
	}
	processor.locker = utils.TernaryFunc(
		processor.sequentialWrite,
		func() tryLocker { return &globalMu },
		func() tryLocker { return &noOpLocker{} },
	)
	return pipeline.NewProcessorInfo(
		"buffered-writer",
		processor,
		pipeline.WithTimeout[[]byte](30*time.Second),
	)
}

func (w *BufferedStreamWriterProcessor) Open(ctx context.Context, log logger.Logger) error {
	// When skipSmallFlushThreshold > 0, keep writes in memory until pending bytes
	// reach the threshold (1 MB by default, 1 KB when SKIP_SMALL_FLUSH=false).
	if w.deferredFileCreation() {
		w.pendingChunks = make([][]byte, 0, 16)
		w.pendingBytes = 0
	} else if err := w.createFileAndWriter(); err != nil {
		return err
	}

	w.logger = log.With("file", w.path)
	w.dataCh = make(chan []byte, w.chanBufferSize)

	if w.sequentialWrite {
		livePeriodicRoundRobin.SetCyclePeriod(w.flushPeriod)
		ch, unreg := livePeriodicRoundRobin.Register(func() bool {
			return w.bufferedBytes.Load() >= int64(w.minPeriodicFlushBytes)
		})
		w.periodicSignalCh = ch
		w.periodicUnregister = unreg
	}

	// Start the periodic writer goroutine.
	w.wait.Go(w.writePeriodically)

	// If periodic fsync or cold-cache release is enabled, start the I/O worker goroutine.
	periodicMode, periodicPeriod := w.periodicIOConfig()
	if periodicMode != periodicIODisabled {
		w.stopCh = make(chan struct{})
		w.wait.Go(func() {
			w.periodicIOWorker(periodicMode, periodicPeriod)
		})
	}

	return nil
}

func (w *BufferedStreamWriterProcessor) periodicIOConfig() (periodicIOMode, time.Duration) {
	if w.syncPeriod > 0 {
		return periodicIOFsync, w.syncPeriod
	}
	if w.coldCacheReleasePeriod > 0 {
		return periodicIOColdRelease, w.coldCacheReleasePeriod
	}
	return periodicIODisabled, 0
}

// Process copies data into the write goroutine's channel and immediately returns,
// decoupling TCP receive from file I/O to prevent backpressure-induced frame drops.
func (w *BufferedStreamWriterProcessor) Process(ctx context.Context, log logger.Logger, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	if err := w.fatalErr(); err != nil {
		return data, err
	}

	cp := w.bytesPool.GetSized(len(data))
	copy(cp, data)

	if !w.enqueue(ctx, cp) {
		w.bytesPool.Put(cp)
		return data, ctx.Err()
	}
	return data, nil
}

func (w *BufferedStreamWriterProcessor) Close() error {
	if w.periodicUnregister != nil {
		w.periodicUnregister()
		w.periodicUnregister = nil
		w.periodicSignalCh = nil
	}
	close(w.dataCh) // Producer closes the channel
	if w.stopCh != nil {
		close(w.stopCh) // Signal periodicIOWorker to stop
	}
	w.wait.Wait()

	if w.deferredFileCreation() && w.file.Load() == nil {
		threshold := w.skipSmallFlushThreshold
		switch {
		case w.pendingBytes == 0:
			return nil
		case w.pendingBytes < threshold:
			w.logger.Warnf("未创建文件且总写入字节数（%d）小于保护阈值（%d），直接丢弃内存中的数据", w.pendingBytes, threshold)
			w.releasePendingChunks()
			return nil
		default:
			if err := w.createFileAndWriter(); err != nil {
				w.logger.Warnf(
					"关闭时最后尝试创建文件失败，丢弃待写数据：pending=%dB threshold=%dB err=%v",
					w.pendingBytes,
					threshold,
					err,
				)
				w.releasePendingChunks()
				return nil
			}
			w.writePendingChunksToWriter()
		}
	}

	if w.writer != nil {
		flushStart := time.Now()
		if err := w.writer.Flush(); err != nil {
			w.logger.Warnf("刷新写入器失败：%v", err)
		} else {
			w.syncBufferedBytes()
			w.emitFlush(time.Since(flushStart), rw.FlushKindClose)
			if file := w.file.Load(); file != nil {
				syncStart := time.Now()
				w.locker.Lock()
				if err := file.Sync(); err != nil {
					w.logger.Warnf("同步文件失败：%v", err)
				} else {
					w.emitSync(time.Since(syncStart), rw.FlushKindClose)
				}
				w.locker.Unlock()
			}
		}
	}

	var closeErr error
	if file := w.file.Load(); file != nil {
		w.logger.Debugf("file path: %s, total written %vB", w.path, w.bytesWritten.Load())
		if w.dropFilePageCache {
			w.locker.Lock()
			if err := filecache.DropOpenFileCache(file); err != nil {
				w.logger.Warnf("释放文件页缓存失败：%v", err)
			} else {
				w.logger.Debugf("释放文件页缓存成功：path=%s", w.path)
			}
			w.locker.Unlock()
		}
		closeErr = file.Close()
	}
	w.writer = nil
	w.file.Store(nil)
	return closeErr
}

// writePeriodically is the single writer goroutine. It owns all access to w.writer
// and w.file reads, decoupling TCP receive from file I/O.
// When dataCh is closed by Close(), it drains any remaining queued data before returning
// so Close can perform a final flush+sync safely.
// enqueue hands cp to the writer goroutine. Backpressure is timed only when the
// queue was already full before this send, so a scheduler preemption while slots
// are free never counts as a wait. Shallow backlogs are not reported: low-bitrate
// reads fill all slots with a few hundred KB, and the first os.Create or Flush at
// recording start must not look like the disk falling behind the stream bitrate.
func (w *BufferedStreamWriterProcessor) enqueue(ctx context.Context, cp []byte) bool {
	// A full queue means this send may block; anything shallower is not backpressure.
	reportable := len(w.dataCh) == cap(w.dataCh) &&
		w.onEnqueueWait != nil &&
		len(cp)*cap(w.dataCh) >= enqueueWaitMinReportBytes

	var waitStart time.Time
	if reportable {
		waitStart = time.Now()
	}

	select {
	case w.dataCh <- cp:
		if reportable {
			w.onEnqueueWait(EnqueueWaitEvent{
				Duration: time.Since(waitStart),
				Bytes:    len(cp),
			})
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (w *BufferedStreamWriterProcessor) writePeriodically() {
	defer w.logger.RecoverPanic("周期写入协程", func(p any) {
		w.setFatal(fmt.Errorf("周期写入协程 panic：%v", p))
		w.drainAfterPanic()
	})
	if w.sequentialWrite && w.periodicSignalCh != nil {
		w.writePeriodicallyCoordinated()
		return
	}
	w.writePeriodicallyWithTimer()
}

func (w *BufferedStreamWriterProcessor) writePeriodicallyCoordinated() {
	for {
		select {
		case data, ok := <-w.dataCh:
			if !ok {
				return
			}
			w.handleDataChunk(data)
		case <-w.periodicSignalCh:
			w.doPeriodicFlush()
		}
	}
}

func (w *BufferedStreamWriterProcessor) writePeriodicallyWithTimer() {
	flushTimer := time.NewTimer(w.flushPeriod + w.flushJitter())
	defer flushTimer.Stop()
	for {
		select {
		case data, ok := <-w.dataCh:
			if !ok {
				return
			}
			w.handleDataChunk(data)
		case <-flushTimer.C:
			w.doPeriodicFlush()
			flushTimer.Reset(w.flushPeriod)
		}
	}
}

func (w *BufferedStreamWriterProcessor) deferredFileCreation() bool {
	return w.skipSmallFlushThreshold > 0
}

func (w *BufferedStreamWriterProcessor) handleDataChunk(data []byte) {
	if w.fatalErr() != nil {
		w.bytesPool.Put(data)
		return
	}
	if w.deferredFileCreation() && w.file.Load() == nil {
		threshold := w.skipSmallFlushThreshold
		w.pendingChunks = append(w.pendingChunks, data)
		w.pendingBytes += len(data)
		if w.pendingBytes < threshold {
			return
		}
		// Buffer threshold reached; create file and flush pending data.
		if err := w.createFileAndWriter(); err != nil {
			if w.pendingBytes <= maxPendingBytesBeforeDrop {
				if w.shouldLogCreateFileFailure() {
					w.logger.Warnf(
						"创建文件失败，暂不丢弃待写数据：pending=%dB chunks=%d limit=%dB suppressed=%d err=%v",
						w.pendingBytes,
						len(w.pendingChunks),
						maxPendingBytesBeforeDrop,
						w.suppressedCreateFailures,
						err,
					)
					w.suppressedCreateFailures = 0
				} else {
					w.suppressedCreateFailures++
				}
				return
			}
			if w.suppressedCreateFailures > 0 {
				w.logger.Warnf("创建文件失败日志节流期间累计 suppressed=%d", w.suppressedCreateFailures)
				w.suppressedCreateFailures = 0
			}
			w.logger.Warnf(
				"创建文件失败且待写数据超过硬阈值，丢弃待写数据以防止内存持续增长：dropped=%dB chunks=%d limit=%dB err=%v",
				w.pendingBytes,
				len(w.pendingChunks),
				maxPendingBytesBeforeDrop,
				err,
			)
			w.releasePendingChunks()
			w.setFatal(ErrPendingOverflow)
			return
		}
		// Reset throttling state after file creation recovers.
		w.lastCreateFileFailureLog = time.Time{}
		w.suppressedCreateFailures = 0
		w.writePendingChunksToWriter()
		return
	}

	if w.writer != nil {
		n, err := w.writer.Write(data)
		w.noteWriteFailure(len(data), n, err)
		w.addWrittenBytes(n)
		w.syncBufferedBytes()
		w.bytesPool.Put(data)
	}
}

func (w *BufferedStreamWriterProcessor) addWrittenBytes(n int) {
	if n <= 0 {
		return
	}
	w.bytesWritten.Add(int64(n))
	if w.onBytesWritten != nil {
		w.onBytesWritten(n)
	}
}

func (w *BufferedStreamWriterProcessor) emitFlush(d time.Duration, kind rw.FlushSyncKind) {
	if w.onFlush == nil {
		return
	}
	w.onFlush(FlushEvent{Duration: d, Kind: kind})
}

func (w *BufferedStreamWriterProcessor) emitSync(d time.Duration, kind rw.FlushSyncKind) {
	if w.onSync == nil {
		return
	}
	w.onSync(SyncEvent{Duration: d, Kind: kind})
}

func (w *BufferedStreamWriterProcessor) syncBufferedBytes() {
	if w.writer == nil {
		w.bufferedBytes.Store(0)
		return
	}
	w.bufferedBytes.Store(int64(w.writer.Buffered()))
}

func (w *BufferedStreamWriterProcessor) doPeriodicFlush() {
	if w.writer == nil {
		return
	}
	if w.writer.Buffered() < w.minPeriodicFlushBytes {
		return
	}
	flushStart := time.Now()
	if err := w.writer.Flush(); err != nil {
		w.logger.Warnf("刷新写入器失败：%v", err)
		return
	}
	w.syncBufferedBytes()
	flushCost := time.Since(flushStart)
	w.emitFlush(flushCost, rw.FlushKindPeriodic)
	if flushCost > defaultSlowFlushWarnThreshold {
		w.logger.Warnf("周期性 flush 较慢：耗时=%s", flushCost)
	}
}

// flushJitter returns a deterministic per-file flush phase offset to reduce
// synchronized flush bursts when multiple streams start around the same time.
func (w *BufferedStreamWriterProcessor) flushJitter() time.Duration {
	if w.flushPeriod <= 1*time.Second {
		return 0
	}
	maxJitter := w.flushPeriod / 2
	if maxJitter <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(w.path))
	return time.Duration(h.Sum64() % uint64(maxJitter))
}

func (w *BufferedStreamWriterProcessor) createFileAndWriter() error {
	if w.file.Load() != nil {
		return nil
	}

	file, err := os.Create(w.path)
	if err != nil {
		return err
	}
	w.file.Store(file)
	w.writer = rw.NewFlushLockedBufferedWriter(file, w.bufferSize, w.locker)
	return nil
}

// periodicIOWorker handles periodic fsync or cold page-cache release in a separate
// goroutine to avoid blocking the main writer loop on slow I/O.
func (w *BufferedStreamWriterProcessor) periodicIOWorker(mode periodicIOMode, period time.Duration) {
	defer w.logger.RecoverPanic("周期 I/O 协程", func(p any) {
		w.setFatal(fmt.Errorf("周期 I/O 协程 panic：%v", p))
	})
	ticker := time.NewTicker(period)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			switch mode {
			case periodicIOFsync:
				w.doPeriodicFsync()
			case periodicIOColdRelease:
				w.doColdCacheRelease()
			}
		case <-w.stopCh:
			return
		}
	}
}

func (w *BufferedStreamWriterProcessor) doPeriodicFsync() {
	file := w.file.Load()
	writer := w.writer
	if file == nil {
		return
	}
	if !w.locker.TryLock() {
		return
	}
	defer w.locker.Unlock()

	syncStart := time.Now()
	if err := file.Sync(); err != nil {
		w.logger.Warnf("同步文件失败：%v", err)
		return
	}
	syncCost := time.Since(syncStart)
	w.emitSync(syncCost, rw.FlushKindPeriodic)
	if syncCost > slowSyncWarnThreshold {
		w.logger.Warnf("周期性 sync 较慢：耗时=%s", syncCost)
	}
	if w.coldCacheReleasePeriod > 0 {
		w.releaseColdPrefixLocked(file, writer, false)
	}
}

func (w *BufferedStreamWriterProcessor) doColdCacheRelease() {
	file := w.file.Load()
	writer := w.writer
	if file == nil || writer == nil {
		return
	}
	if !w.locker.TryLock() {
		return
	}
	defer w.locker.Unlock()
	w.releaseColdPrefixLocked(file, writer, true)
}

func (w *BufferedStreamWriterProcessor) releaseColdPrefixLocked(file *os.File, writer *rw.FlushLockedBufferedWriter, syncBeforeDrop bool) {
	if writer == nil {
		return
	}
	onDisk := w.bytesWritten.Load() - int64(writer.Buffered())
	plan, ok := planColdRelease(onDisk, w.releasedThrough, w.bufferSize)
	if !ok {
		return
	}

	releaseStart := time.Now()
	var err error
	if syncBeforeDrop {
		err = filecache.ReleaseColdRange(file, plan.Offset, plan.Length)
	} else {
		err = filecache.DropPageCacheRange(file, plan.Offset, plan.Length)
	}
	if err != nil {
		w.logger.Warnf("冷缓存释放失败：offset=%d length=%d err=%v", plan.Offset, plan.Length, err)
		return
	}
	w.releasedThrough = plan.NewEnd
	if syncBeforeDrop {
		w.logger.Debugf("冷缓存释放成功（sync+fadvise）：path=%s offset=%d length=%d releasedThrough=%d", w.path, plan.Offset, plan.Length, w.releasedThrough)
	} else {
		w.logger.Debugf("冷缓存释放成功（fadvise）：path=%s offset=%d length=%d releasedThrough=%d", w.path, plan.Offset, plan.Length, w.releasedThrough)
	}
	if releaseCost := time.Since(releaseStart); releaseCost > slowSyncWarnThreshold {
		w.logger.Warnf("冷缓存释放较慢：耗时=%s releasedThrough=%d", releaseCost, w.releasedThrough)
	}
}

func (p *BufferedStreamWriterProcessor) applyOptions(opts ...BufferedStreamWriterOptions) {
	for _, opt := range opts {
		opt(p)
	}
}

func WithDropFilePageCache(enabled bool) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.dropFilePageCache = enabled
	}
}

func WithSkipSmallFlushThreshold(threshold int) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.skipSmallFlushThreshold = threshold
		p.skipSmallFlushThresholdSet = true
	}
}

func WithBufferSize(size int) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.bufferSize = size
	}
}

// WithSyncPeriod sets the periodic fsync interval. Pass 0 to disable periodic
// fsync entirely (fsync only on Close). When enabled, cold page-cache release
// runs after each successful fsync (fadvise only). Mutually exclusive with a
// separate cold-cache release timer.
func WithSyncPeriod(period time.Duration) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.syncPeriod = period
	}
}

// WithColdCacheReleasePeriod sets how often cold file prefixes are synced and
// dropped from the page cache during recording. Pass 0 to disable.
func WithColdCacheReleasePeriod(period time.Duration) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.coldCacheReleasePeriod = period
	}
}

// WithFlushPeriod sets how often the buffered writer flushes data to the OS.
// Larger periods reduce flush frequency and SD card wear.
func WithFlushPeriod(period time.Duration) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		if period > 0 {
			p.flushPeriod = period
		}
	}
}

// WithChanBufferSize sets the number of data chunks that can be queued in the
// write channel before Process blocks. Larger values trade memory for more
// tolerance to bursty write latency.
func WithChanBufferSize(size int) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		if size > 0 {
			p.chanBufferSize = size
		}
	}
}

// WithBytesPool configures a sized byte pool to reuse buffers during copying,
// reducing GC pressure. It accepts both the normal bucketed pool and the
// fixed-size pool used by lightweight writers such as danmaku recording.
//
//	pool := pool.NewBucketedBytesPool(512 * 1024)
//	writer := NewBufferedStreamWriter(path, WithBytesPool(pool))
func WithBytesPool(bp pool.SizedBytesPool) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.bytesPool = bp
	}
}

// WithSequentialWrite enables global flush locking to serialize all flush/write
// operations across multiple BufferedStreamWriterProcessor instances. This is useful
// when multiple streams write to the same physical disk and you want to prevent
// simultaneous flush bursts from causing I/O peaks. Default is disabled (no locking).
func WithSequentialWrite(enabled bool) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.sequentialWrite = enabled
	}
}

// WithMinPeriodicFlushBytes sets the minimum buffered bytes required before a
// coordinated periodic flush runs. Defaults to bufferSize/4 (minimum 64KB).
func WithMinPeriodicFlushBytes(n int) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		if n > 0 {
			p.minPeriodicFlushBytes = n
		}
	}
}

func WithOnBytesWritten(fn func(n int)) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.onBytesWritten = fn
	}
}

func WithOnFlush(fn func(FlushEvent)) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.onFlush = fn
	}
}

func WithOnSync(fn func(SyncEvent)) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.onSync = fn
	}
}

func WithOnEnqueueWait(fn func(EnqueueWaitEvent)) BufferedStreamWriterOptions {
	return func(p *BufferedStreamWriterProcessor) {
		p.onEnqueueWait = fn
	}
}

// --- private: fatal marking and chunk-buffer helpers ---

func (w *BufferedStreamWriterProcessor) setFatal(err error) {
	if err == nil || w.fatal.Load() != nil {
		return
	}
	w.fatal.Store(&writerFatalErr{err: err})
}

// drainAfterPanic non-blockingly drains already-buffered chunks from dataCh
// (returning them to the pool) so that a Process blocked on sending unblocks;
// subsequent Process calls return via the fatalErr() check with the panic
// converted into a normal error, letting the recorder rotate into a new file.
func (w *BufferedStreamWriterProcessor) drainAfterPanic() {
	for {
		select {
		case data, ok := <-w.dataCh:
			if !ok {
				return
			}
			w.bytesPool.Put(data)
		default:
			return
		}
	}
}

func (w *BufferedStreamWriterProcessor) fatalErr() error {
	p := w.fatal.Load()
	if p == nil {
		return nil
	}
	return p.err
}

func (w *BufferedStreamWriterProcessor) noteWriteFailure(chunkLen, n int, err error) {
	if w.fatalErr() != nil {
		return
	}
	if err != nil {
		w.logger.Warnf("写入数据失败：%v", err)
		w.setFatal(fmt.Errorf("写入数据失败: %w", err))
		return
	}
	if n != chunkLen {
		w.logger.Warnf("写入数据长度不完整：%d/%d", n, chunkLen)
		w.setFatal(fmt.Errorf("写入数据失败: %w", io.ErrShortWrite))
	}
}

func (w *BufferedStreamWriterProcessor) releasePendingChunks() {
	for _, chunk := range w.pendingChunks {
		w.bytesPool.Put(chunk)
	}
	w.pendingChunks = nil
	w.pendingBytes = 0
}

func (w *BufferedStreamWriterProcessor) writePendingChunksToWriter() {
	for _, chunk := range w.pendingChunks {
		if w.fatalErr() != nil {
			w.bytesPool.Put(chunk)
			continue
		}
		n, err := w.writer.Write(chunk)
		w.noteWriteFailure(len(chunk), n, err)
		w.addWrittenBytes(n)
		w.bytesPool.Put(chunk)
	}
	w.pendingChunks = w.pendingChunks[:0]
	w.pendingBytes = 0
	w.syncBufferedBytes()
}

func (w *BufferedStreamWriterProcessor) shouldLogCreateFileFailure() bool {
	now := time.Now()
	if w.lastCreateFileFailureLog.IsZero() || now.Sub(w.lastCreateFileFailureLog) >= createFileFailureLogInterval {
		w.lastCreateFileFailureLog = now
		return true
	}
	return false
}
