package recorder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/processors"
	rs "github.com/bilirec/bilirec/internal/record_strategies"
	"github.com/bilirec/bilirec/internal/services/convert"
	"github.com/bilirec/bilirec/internal/services/danmaku"
	"github.com/bilirec/bilirec/internal/services/notify"
	"github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/internal/services/stream"
	"github.com/bilirec/bilirec/internal/services/subtitle"
	"github.com/bilirec/bilirec/internal/services/webhook"
	"github.com/bilirec/bilirec/pkg/ds"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/tx"
	"github.com/bilirec/bilirec/utils"
	"github.com/puzpuzpuz/xsync/v4"
	"go.uber.org/fx"
)

var log = logger.Named("recorder")

type RecordStatus string

const (
	Recording  RecordStatus = "recording"
	Recovering RecordStatus = "recovering"
	Idle       RecordStatus = "idle"
)

var (
	//idlePtr       = new(Idle)
	recordingPtr  = new(Recording)
	recoveringPtr = new(Recovering)
)

var (
	ErrMaxConcurrentRecordingsReached = errors.New("已达到最大并发录制数")
	ErrRecordingStarted               = errors.New("录制已开始")
	ErrRecordRecovering               = errors.New("录制正在恢复流")
	ErrRecordingPending               = errors.New("录制正在启动中")
	ErrStreamNotLive                  = errors.New("该房间当前未在直播")
	ErrEmptyStreamURLs                = errors.New("没有可用的流 URL")
	ErrStreamURLsUnreachable          = errors.New("所有流 URL 均不可达")
	ErrRoomBanned                     = errors.New("该房间已被封禁")
	ErrRoomEncrypted                  = errors.New("该房间已加密")
	ErrInsufficientDiskSpace          = errors.New("磁盘空间不足")
	ErrLiveAPI                        = errors.New("直播信息接口失败")
)

type Service struct {
	st           *stream.Service
	cv           *convert.Service
	nt           *notify.Service
	wh           *webhook.Service
	dm           *danmaku.Service
	subtitles    *subtitle.Service
	preview      *preview.Service
	bilic        *bilibili.Client
	m            *metrics.Exporter
	recording    *xsync.Map[int, *Info]
	writingFiles ds.Set[string]
	pipes        *xsync.Map[int, *pipeline.Pipe[[]byte]]

	cfg   *config.Config
	ctx   context.Context
	wg    sync.WaitGroup
	reser tx.Coordinator[int]

	// stopHooks fire when Stop tears down a task. Registered during wiring only;
	// process shutdown cancels the recorder context without calling Stop, so they
	// never fire for a graceful exit.
	stopHooksMu sync.RWMutex
	stopHooks   []StopHook
}

func NewService(
	lc fx.Lifecycle,
	st *stream.Service,
	cv *convert.Service,
	nt *notify.Service,
	dm *danmaku.Service,
	subtitles *subtitle.Service,
	previewSvc *preview.Service,
	bilic *bilibili.Client,
	cfg *config.Config,
	m *metrics.Exporter,
	webhookSvc *webhook.Service,
) *Service {

	ctx, cancel := context.WithCancel(context.Background())

	r := &Service{
		st:           st,
		cv:           cv,
		nt:           nt,
		dm:           dm,
		subtitles:    subtitles,
		preview:      previewSvc,
		bilic:        bilic,
		m:            m,
		recording:    xsync.NewMap[int, *Info](),
		writingFiles: ds.NewSyncedSet[string](),
		pipes:        xsync.NewMap[int, *pipeline.Pipe[[]byte]](),
		cfg:          cfg,
		ctx:          ctx,
	}
	if cfg.WebhookConfigured() {
		r.wh = webhookSvc
	}

	r.reser = tx.NewPending(
		func(roomId int, pendingStart ds.Set[int]) error {
			if status := r.GetStatus(roomId); status == Recording {
				return ErrRecordingStarted
			}

			if (r.recording.Size() + pendingStart.Size()) > r.cfg.MaxConcurrentRecordings {
				if existing, ok := r.recording.Load(roomId); !ok { // if not recovering existing recording
					return ErrMaxConcurrentRecordingsReached
				} else if status := existing.status.Load(); status != recoveringPtr { // not recovering
					return ErrMaxConcurrentRecordingsReached
				}
			}

			return nil
		},
	)

	cv.SetActiveRecordingsGetter(r.ListRecordingSize)

	lc.Append(fx.StopHook(func() {
		cancel()
		r.wg.Wait()
		r.subtitles.WaitIdle()
	}))
	return r
}

func (r *Service) Start(roomId int, options ...RecordStartOption) error {
	switch r.GetStatus(roomId) {
	case Recording:
		return ErrRecordingStarted
	case Recovering:
		return ErrRecordRecovering
	}

	startOptions := newRecordStartOptions()
	for _, option := range options {
		if option != nil {
			option(&startOptions)
		}
	}

	ctx, cancel := context.WithCancel(r.ctx)
	adopted := false
	defer func() {
		if !adopted {
			cancel()
		}
	}()

	// Periodic slow I/O from the previous session can land after Stop cleared the
	// room, so drop that residue before this session starts counting.
	r.nt.ClearRecordingMetricsAlerts(roomId)

	err := r.internalStart(internalStartParams{
		roomId: roomId,
		opts:   startOptions,
		ctx:    ctx,
		cancel: cancel,
		mode:   startModeUser,
	})
	if err == nil {
		adopted = true
	} else if reason, ok := startFailureReason(err); ok {
		r.m.RecordingStartFailed(roomId, reason)
	}
	return err
}

func (r *Service) Stop(roomId int) bool {
	r.nt.ClearRecordingMetricsAlerts(roomId)

	// Notify while the task is still registered so a status poller never
	// observes "idle without a stop reason" between teardown and notification.
	if _, ok := r.recording.Load(roomId); ok {
		r.notifyStopHooks(roomId)
	}

	info, hasRecording := r.recording.LoadAndDelete(roomId)
	pipe, hasPipe := r.pipes.LoadAndDelete(roomId)

	if hasRecording {
		info.cancel()
		r.m.RecordingStopped(roomId)
		r.emitSessionEnded(info)
		r.m.UnregisterRecorderRoom(roomId)
	} else {
		log.Warnf("未找到房间 %d 的录制任务", roomId)
	}

	if hasPipe && !hasRecording {
		log.Warnf("发现房间 %d 的孤立管道，正在关闭...", roomId)
		pipe.Close()
	}

	return hasRecording
}

func (r *Service) prepare(roomId int, ch <-chan []byte, strategy rs.RecordStrategy, ctx context.Context, info *Info, scheduleDurationCheck bool) error {
	r.wg.Go(func() {
		defer log.RecoverPanic(fmt.Sprintf("房间 %d 录制循环", roomId))
		defer r.recover(roomId)
		err := r.rotate(roomId, ch, strategy, info, ctx, scheduleDurationCheck)
		if err != nil {
			log.Errorf("轮转录制失败：%v", err)
		}
	})

	if scheduleDurationCheck {
		go r.checkRecordingDurationPeriodically(roomId, ctx, info.maxDuration)
	}
	return nil
}

func (r *Service) rotate(roomId int, ch <-chan []byte, strategy rs.RecordStrategy, info *Info, ctx context.Context, userStart bool) error {
	l := log.With("room", roomId)
	defer strategy.Close()

	segment := 0
	state := &rs.RotationState{Data: map[string][]byte{}}
	hooks := r.pipelineHooks(info.streamObs)
	for {
		outputPath, err := r.rotateFilePath(info, segment, strategy.FileExtension())
		if err != nil {
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法准备文件路径：%v", err)
		}
		info.SetOutputPath(outputPath)

		segmentOpen := time.Now()

		// 弹幕录制与视频管道完全解耦：仅在此非阻塞地启动/轮换，
		// 失败或缺失不影响录播。userStart 仅在使用者发起的首次分段为 true。
		// 视频分段未保留时 finalize 会 Discard 对应 sidecar。
		pipe, err := strategy.BuildPipeline(ctx, outputPath, state, hooks)
		if err != nil {
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法构建管道：%v", err)
		}
		pipe.AddProcessors(r.preview.Tap(roomId, outputPath, strategy.FileExtension(), info.isAudioOnly.Load()))
		// 字幕在写盘和预览之后：解析失败或变慢不能挡住当前 chunk 的录像与预览。
		if info.startOptions.recordSubtitle && !info.isAudioOnly.Load() {
			pipe.AddProcessors(r.subtitles.NewPipelineProcessor(outputPath))
			log.Infof("字幕扫描已挂上 room=%d path=%s", roomId, outputPath)
		} else if info.startOptions.recordSubtitle {
			log.Infof("字幕扫描已跳过（仅录音） room=%d path=%s", roomId, outputPath)
		}

		startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
		if err := pipe.Open(startCtx); err != nil {
			startCancel()
			r.m.RecordingPipelineError(roomId, metrics.ReasonOpen)
			return fmt.Errorf("无法打开管道：%v", err)
		}
		startCancel()

		if !(segment == 0 && userStart) {
			r.m.RecordingRotation(roomId)
		}

		info.segmentOpenTime = segmentOpen
		r.emitFileOpening(roomId, info, outputPath)

		if info.startOptions.recordDanmaku {
			if segment == 0 && userStart {
				r.dm.StartSession(roomId, info.ctx, outputPath, danmakuRoomMeta(info.room), segmentOpen)
			} else {
				r.dm.Rotate(roomId, outputPath, segmentOpen)
			}
		}

		r.writingFiles.Add(filepath.Base(info.OutputPath()))
		r.pipes.Store(roomId, pipe)

		err = r.rev(roomId, ch, info, ctx, pipe)
		if err != nil {
			handle := strategy.HandleErr(err)
			switch handle.Action {
			case rs.ErrActionRotate:
				l.Infof("收到策略要求轮转文件的信号，开始分割录制文件: %v", err)
				if handle.State == nil {
					state = &rs.RotationState{Data: map[string][]byte{}}
				} else {
					state = handle.State
				}
				segment++
				continue
			case rs.ErrActionAbort:
				reason := metrics.ReasonOther
				if errors.Is(err, processors.ErrNotFlvFile) {
					reason = metrics.ReasonNotFLV
				}
				r.m.RecordingPipelineError(roomId, reason)
				l.Infof("收到录制停止信号：%v", err)
				if handle.AbortDelay > 0 {
					timer := time.NewTimer(handle.AbortDelay)
					select {
					case <-timer.C:
					case <-ctx.Done():
						timer.Stop()
					}
				}
			default:
				r.m.RecordingPipelineError(roomId, metrics.ReasonOther)
				l.Errorf("写入文件失败：%v", err)
			}
		}
		break
	}
	return nil
}

func (r *Service) rev(roomId int, ch <-chan []byte, info *Info, ctx context.Context, pipe *pipeline.Pipe[[]byte]) error {
	log := log.With("room", roomId)
	r.m.StreamConnectionActive(roomId, true)
	defer func() {
		// Stop() already calls RecordingStopped + UnregisterRecorderRoom; clearing
		// connection here would re-register the gauge at 0 after unregister.
		if _, stillRecording := r.recording.Load(roomId); stillRecording {
			r.m.StreamConnectionActive(roomId, false)
		}
		pipe.Close()
		outputPath := info.OutputPath()
		go r.finalize(roomId, info, outputPath, info.isAudioOnly.Load())
	}()
	for data := range ch {
		info.streamObs.AddBytesRead(len(data))
		result, err := pipe.Process(ctx, data)
		if info.chunkPool != nil && cap(data) > 0 {
			info.chunkPool.Put(data[:cap(data)])
		}
		if err != nil {
			// "abandoned" bytes = pipeline output size at the moment of error, not input size.
			// Observed values:
			//   0B    — split at chunk boundary, no carried bytes (most common, harmless)
			//   ~4.6KB — carried bytes from a rotation split; replayed into next segment, not lost
			// At 6 Mbps, 5000B ≈ 6 ms ≈ <0.25 frame at 60 fps — imperceptible in recordings.
			if len(result) > 0 {
				log.Warnf("已丢弃流数据分片：%dB", len(result))
			}
			return err
		}
	}
	return nil
}

func (r *Service) checkRecordingDurationPeriodically(roomId int, ctx context.Context, maxDuration time.Duration) {
	log := log.With("room", roomId)

	// 0 means unlimited — skip the time-limit loop entirely
	if maxDuration == 0 {
		log.Info("录制时长：无限制")
		return
	}

	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			info, ok := r.recording.Load(roomId)
			if !ok {
				return
			}
			elapsed := time.Since(info.startTime)
			if elapsed >= maxDuration {
				log.Infof("已达到最大录制时长（%v），正在停止", elapsed.Round(time.Minute))
				r.stopAndPublish(roomId, info)
				return
			}

			if int(elapsed.Minutes())%30 == 0 {
				remaining := maxDuration - elapsed
				readMB := info.stats.BytesRead.Load() / 1024 / 1024
				log.Infof("录制中：已用时 %v，剩余 %v，%d MB", elapsed.Round(time.Minute), remaining.Round(time.Minute), readMB)
			}

		case <-ctx.Done():
			return
		}
	}
}

// Note: Each recovery attempt creates a NEW file with a new fileTime stamp
// (second-granularity, strictly after the previous fileTime). Duration still
// uses startTime; -N suffixes are only for live rotation within one fileTime.
// Multiple files per session is expected.
func (r *Service) recover(roomId int) {
	l := log.With("room", roomId)
	info, ok := r.recording.Load(roomId)
	if !ok {
		l.Debugf("未找到录制任务，跳过恢复")
		return
	} else if status := info.status.Load(); status == recoveringPtr {
		l.Infof("当前正在恢复流，跳过本次恢复")
		return
	}
	l.Infof("正在尝试恢复流录制...")

	info.status.Store(recoveringPtr)
	r.m.StreamConnectionActive(roomId, false)
	r.m.RecordingRecovering(roomId, true)
	attempt := 1
	retryStart := time.Now()
	for {
		if err := info.ctx.Err(); err != nil {
			l.Infof("录制任务已停止，终止恢复")
			return
		}

		err := r.internalStart(internalStartParams{
			roomId:  roomId,
			opts:    info.startOptions,
			ctx:     info.ctx,
			mode:    startModeRecovery,
			session: info,
		})
		if err == nil {
			l.Info("直播流恢复成功")
			r.m.RecordingRecoverySucceeded(roomId)
			r.m.RecordingRecovering(roomId, false)
			info.backoff.Reset()
			return
		}

		switch err {
		case ErrMaxConcurrentRecordingsReached:
			l.Infof("因以下原因停止恢复：%v", err)
			r.giveUpRecover(roomId, info, metrics.ReasonConcurrent)
			return
		case ErrRoomEncrypted:
			l.Infof("直播间为付费直播，不再恢复")
			r.giveUpRecover(roomId, info, metrics.ReasonEncrypted)
			return
		case ErrRoomBanned:
			l.Infof("直播间已封禁，不再恢复")
			r.giveUpRecover(roomId, info, metrics.ReasonBanned)
			return
		default:

			// Should check if recording was manually stopped
			if _, ok := r.recording.Load(roomId); !ok || errors.Is(err, context.Canceled) {
				l.Infof("重试期间录制任务已移除，不再恢复")
				return
			}

			// ErrStreamNotLive 是正常下播後的重試，不算斷線恢復
			if err != ErrStreamNotLive {
				r.m.AddRecovery(roomId)
			}

			nextSleep := info.backoff.Next()

			// if the error is stream not live, we should retry until max retry minutes reached, instead of max attempts, since the stream may be live again after some time
			if err == ErrStreamNotLive {
				// use r.cfg.MaxRetryMinutes to limit the total retry duration, instead of max attempts, since the stream may be live again after some time
				if time.Since(retryStart) >= time.Duration(r.cfg.MaxRetryMinutes)*time.Minute {
					l.Infof("直播已下线且已达到最长重试时间 (%d 分钟)，不再恢复", r.cfg.MaxRetryMinutes)
					r.giveUpRecover(roomId, info, metrics.ReasonNotLiveTimeout)
					return
				}
			} else if attempt >= r.cfg.MaxRecoveryAttempts {
				l.Infof("已达到最大恢复次数（%d），不再恢复", r.cfg.MaxRecoveryAttempts)
				r.giveUpRecover(roomId, info, metrics.ReasonMaxAttempts)
				return
			} else {
				l.Warnf("第 %d 次恢复失败：%v", attempt, err)
				l.Infof("将在 %d 秒后重试恢复流录制...", int(nextSleep.Seconds()))
			}

			timer := time.NewTimer(nextSleep)
			select {
			case <-timer.C:
				attempt++
				continue
			case <-info.ctx.Done():
				l.Infof("录制任务已停止，终止恢复流程")
				timer.Stop()
				return
			case <-r.ctx.Done():
				l.Infof("服务正在停止，终止恢复流程")
				timer.Stop()
				return
			}

		}
	}
}

func (r *Service) finalize(roomId int, info *Info, outputPath string, audioOnly bool) {
	if info == nil {
		log.Warnf("跳过房间 %d 的收尾：录制信息为空", roomId)
		return
	}
	if outputPath == "" {
		log.Warnf("跳过房间 %d 的收尾：输出路径为空", roomId)
		return
	}

	if info.startOptions.recordSubtitle {
		r.subtitles.Wait(outputPath)
	}
	defer r.writingFiles.Remove(filepath.Base(outputPath))

	_, err := os.Stat(outputPath)
	if err != nil && os.IsNotExist(err) {
		log.Debugf("文件因为过小被而没有写入，跳过收尾：%s", outputPath)
		if info.startOptions.recordDanmaku {
			r.dm.Discard(roomId, outputPath)
		}
		if info.startOptions.recordSubtitle {
			_ = utils.RemoveIfExists(utils.SidecarPathForVideo(outputPath, ".vtt"))
		}
		r.m.RecordingSegmentDiscarded(roomId, metrics.ReasonSkippedSmall)
		return
	} else if err != nil {
		log.Errorf("获取房间 %d 录制文件状态失败：%v", roomId, err)
		r.m.RecordingSegmentDiscarded(roomId, metrics.ReasonStatError)
		return
	}

	if !r.cfg.ConvertToMp4 {
		log.Debug("不需要转换，跳过收尾")
		r.emitFileClosed(roomId, info, outputPath)
		return
	}

	// 跳过已经转换为 mp4 的文件
	if filepath.Ext(outputPath) == ".mp4" {
		log.Debugf("已经转换为 mp4，跳过收尾: %s", outputPath)
		r.emitFileClosed(roomId, info, outputPath)
		return
	}

	if r.ctx.Err() != nil {
		log.Infof("服务正在停止，跳过房间 %d 的入队转码", roomId)
		return
	}

	// process finalization via convert service
	r.registerConvertSegmentMeta(outputPath, info)
	if queue, err := r.cv.Enqueue(outputPath, utils.Ternary(audioOnly, "m4a", "mp4"), r.cfg.DeleteSourceAfterConvert); err != nil {
		log.Errorf("为房间 %d 入队转码失败：%v", roomId, err)
		log.Warnf("你可能需要为房间 %d 手动转码", roomId)
	} else {
		log.Infof("已为房间 %d 入队转码任务：%s", roomId, queue.TaskID)
		log.Infof("输出路径将是：%s", queue.OutputPath)
	}
}

func (r *Service) stopAndPublish(roomId int, info *Info) {
	r.Stop(roomId)
	r.nt.PublishLiveState(roomId, info.room.Uname, info.room.Title, notify.LiveStateRecordStopped)
}

func (r *Service) giveUpRecover(roomId int, info *Info, reason string) {
	r.m.RecordingGaveUp(roomId, reason)
	r.stopAndPublish(roomId, info)
}

// fileTime is used for the filename timestamp; startTime is for duration accounting.
func (r *Service) rotateFilePath(info *Info, segment int, ext string) (string, error) {
	dirPath := fmt.Sprintf("%s/%s-%d", r.cfg.OutputDir, info.room.Uname, info.room.RoomID)
	if err := os.MkdirAll(dirPath, 0755); err != nil {
		return "", err
	}
	safeTitle := utils.TruncateString(utils.SanitizeFilename(info.room.Title), 20)
	stamp := info.fileTime.Format("20060102_150405")
	if segment == 0 {
		return fmt.Sprintf("%s/%s-%s%s", dirPath, safeTitle, stamp, ext), nil
	} else {
		return fmt.Sprintf("%s/%s-%s-%d%s", dirPath, safeTitle, stamp, segment, ext), nil
	}
}

func danmakuRoomMeta(room *bilibili.LiveRoomInfoDetail) danmaku.RoomMeta {
	if room == nil {
		return danmaku.RoomMeta{}
	}
	return danmaku.RoomMeta{
		RoomID:  room.RoomID,
		ShortID: room.ShortID,
		Uname:   room.Uname,
		Title:   room.Title,
	}
}

func startFailureReason(err error) (string, bool) {
	if err == nil ||
		errors.Is(err, ErrRecordingStarted) ||
		errors.Is(err, ErrRecordRecovering) ||
		errors.Is(err, ErrRecordingPending) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, tx.ErrTxnClosed) {
		return "", false
	}
	switch {
	case errors.Is(err, ErrStreamNotLive):
		return metrics.ReasonNotLive, true
	case errors.Is(err, ErrEmptyStreamURLs):
		return metrics.ReasonEmptyURLs, true
	case errors.Is(err, ErrStreamURLsUnreachable):
		return metrics.ReasonUnreachable, true
	case errors.Is(err, ErrInsufficientDiskSpace):
		return metrics.ReasonDisk, true
	case errors.Is(err, ErrMaxConcurrentRecordingsReached):
		return metrics.ReasonConcurrent, true
	case errors.Is(err, ErrRoomBanned):
		return metrics.ReasonBanned, true
	case errors.Is(err, ErrRoomEncrypted):
		return metrics.ReasonEncrypted, true
	case errors.Is(err, ErrLiveAPI):
		return metrics.ReasonAPI, true
	default:
		return metrics.ReasonOther, true
	}
}
