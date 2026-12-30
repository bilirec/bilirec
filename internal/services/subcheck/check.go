package subcheck

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/services/notify"
	"github.com/bilirec/bilirec/internal/services/recorder"
	"github.com/bilirec/bilirec/internal/services/room"
	"github.com/bilirec/bilirec/internal/services/subscribe"
	"github.com/bilirec/bilirec/internal/services/webhook"
	"github.com/bilirec/bilirec/pkg/backoff"
	"github.com/bilirec/bilirec/pkg/coordinator"
	"github.com/bilirec/bilirec/pkg/db"
	"github.com/bilirec/bilirec/pkg/fp"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/puzpuzpuz/xsync/v4"
	"go.uber.org/fx"
)

var log = logger.Named("subcheck")

const (
	sessionKeysBucketName = "SubCheck_LiveStates"
	// maxAutoStartAttempts counts the first try plus one retry per autoStartRetryDelays entry.
	maxAutoStartAttempts = 6
	autoStartRetryTick   = 500 * time.Millisecond

	// lastStopReasonStopped marks a live session whose recording was ended by
	// application logic (manual stop, duration limit, recovery give-up). Such a
	// session must not be auto-resumed after a restart.
	lastStopReasonStopped = "stopped"

	// persistQueueSize bounds the pending bucket writes. Overflow is dropped;
	// memory state stays authoritative and the next change rewrites it.
	persistQueueSize = 64
)

// autoStartRetryDelays is the wait before each fast retry after a failed auto-start.
var autoStartRetryDelays = []time.Duration{time.Second, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second}

type autoStartRetry struct {
	sessionKey string
	attempts   int
	dueAt      time.Time
	delays     *backoff.Sequence
}

type Service struct {
	subSvc          *subscribe.Service
	roomSvc         *room.Service
	recSvc          *recorder.Service
	notifySvc       *notify.Service
	wh              *webhook.Service
	webhookOn       bool
	m              *metrics.Exporter
	bucket         *db.Bucket
	sessionKeys    *xsync.Map[int, liveStateRecord]
	autoStartRetry *xsync.Map[int, autoStartRetry]
	coordinator    *coordinator.RoundRobin
	shardCount     int
	shardStops     []func()

	// persistCh serializes bucket writes off the caller goroutine. Memory state
	// is authoritative; the worker only mirrors it to bbolt.
	persistCh chan int

	checkInterval  time.Duration
	scheduleParams scheduleParams
	lastRescale    time.Time
	scheduleMu     sync.Mutex
	jitterSecs     int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewService(lc fx.Lifecycle, cfg *config.Config, subSvc *subscribe.Service, roomSvc *room.Service, recSvc *recorder.Service, notifySvc *notify.Service, m *metrics.Exporter, webhookSvc *webhook.Service) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		subSvc:         subSvc,
		roomSvc:        roomSvc,
		recSvc:         recSvc,
		notifySvc:      notifySvc,
		webhookOn:      cfg.WebhookConfigured(),
		m:              m,
		sessionKeys:    xsync.NewMap[int, liveStateRecord](),
		autoStartRetry: xsync.NewMap[int, autoStartRetry](),
		persistCh:      make(chan int, persistQueueSize),
		ctx:            ctx,
		cancel:         cancel,
	}
	if cfg.WebhookConfigured() {
		s.wh = webhookSvc
	}

	lc.Append(fx.StartStopHook(
		func() error { return s.start(cfg) },
		s.stop,
	))
	return s
}

func (s *Service) start(cfg *config.Config) error {
	client, err := db.Open(cfg.DatabaseDir + string(os.PathSeparator) + "subcheck.db")
	if err != nil {
		return err
	}
	bucket, err := client.Bucket(sessionKeysBucketName)
	if err != nil {
		return err
	}
	s.bucket = bucket
	s.loadSessionState()

	s.recSvc.RegisterStopHook(s.markStoppedByLogic)

	s.scheduleParams = scheduleParamsFromConfig(
		cfg.SubcheckRoomsPerShard,
		cfg.SubcheckTickSecs,
		cfg.SubcheckMinIntervalSecs,
		cfg.SubcheckMaxIntervalSecs,
		cfg.SubcheckMaxShards,
	)
	s.jitterSecs = cfg.SubcheckJitterSecs
	roomCount, err := s.countLiveCheckRooms()
	if err != nil {
		log.Warnf("启动时统计订阅检查房间数失败：%v", err)
		roomCount = 0
	}
	sched := computeSchedule(roomCount, s.scheduleParams)
	s.shardCount = sched.shards
	s.checkInterval = sched.interval
	log.Infof("subcheck 调度：rooms=%d shards=%d interval=%s", roomCount, sched.shards, sched.interval)

	s.coordinator = coordinator.NewRoundRobin(s.checkInterval)
	// Keep one shard tick responsive when shard count is large.
	s.coordinator.SetMinTick(time.Second)

	s.wg.Add(1)
	go s.loop()
	s.wg.Add(1)
	go s.retryLoop()
	s.wg.Add(1)
	go s.persistLoop()
	return nil
}

// loadSessionState restores session keys and lastStopReason from the bucket,
// rewriting legacy values to JSON so the compatibility branches in
// parseLiveStateRecord can eventually be deleted.
func (s *Service) loadSessionState() {
	legacyKeys := make(map[int]liveStateRecord)
	if err := s.bucket.ForEach(func(k, v []byte) error {
		roomID, err := strconv.Atoi(string(k))
		if err != nil {
			return nil // skip invalid keys
		}
		rec, ok := parseLiveStateRecord(v)
		if !ok {
			return nil
		}
		s.sessionKeys.Store(roomID, rec)
		if v[0] != '{' {
			legacyKeys[roomID] = rec
		}
		return nil
	}); err != nil {
		log.Warnf("读取会话状态失败：%v", err)
		return
	}

	// Rewrite after ForEach so a write transaction is not nested in the open
	// read transaction.
	for roomID, rec := range legacyKeys {
		payload, err := encodeLiveStateRecord(rec)
		if err != nil {
			log.Warnf("编码房间 %d 会话状态失败：%v", roomID, err)
			continue
		}
		if err := s.bucket.Put([]byte(strconv.Itoa(roomID)), payload); err != nil {
			log.Warnf("重写房间 %d 会话状态失败：%v", roomID, err)
		}
	}
}

func (s *Service) stop() error {
	s.cancel()
	s.wg.Wait()
	return s.bucket.Close()
}

// queuePersist schedules a bucket write for one room without blocking the
// caller. Memory state is authoritative; a dropped item is rewritten by the
// next change or by the startup reload.
func (s *Service) queuePersist(roomID int) {
	select {
	case s.persistCh <- roomID:
	default:
		log.Warnf("会话状态落盘队列已满，房间 %d 稍后补写", roomID)
	}
}

func (s *Service) persistLoop() {
	defer s.wg.Done()
	for {
		select {
		case roomID := <-s.persistCh:
			s.persistSessionState(roomID)
		case <-s.ctx.Done():
			s.drainPersist()
			return
		}
	}
}

func (s *Service) drainPersist() {
	for {
		select {
		case roomID := <-s.persistCh:
			s.persistSessionState(roomID)
		default:
			return
		}
	}
}

// persistSessionState mirrors the current in-memory state for one room, or
// deletes the key when the session is gone.
func (s *Service) persistSessionState(roomID int) {
	key := []byte(strconv.Itoa(roomID))
	rec, ok := s.sessionKeys.Load(roomID)
	if !ok {
		if err := s.bucket.Delete(key); err != nil {
			log.Warnf("清理房间 %d 会话状态失败：%v", roomID, err)
		}
		return
	}
	payload, err := encodeLiveStateRecord(rec)
	if err != nil {
		log.Warnf("编码房间 %d 会话状态失败：%v", roomID, err)
		return
	}
	if err := s.bucket.Put(key, payload); err != nil {
		log.Warnf("保存房间 %d 会话状态失败：%v", roomID, err)
	}
}

func (s *Service) loop() {
	defer s.wg.Done()

	// 起始掃描 panic 只丟掉這一輪；分片註冊與等待 ctx 必須照常進行。
	s.initialScan()

	maxShards := s.scheduleParams.maxShards
	s.shardStops = make([]func(), 0, maxShards)
	for shard := range maxShards {
		ch, unregister := s.coordinator.Register(nil)
		s.shardStops = append(s.shardStops, unregister)
		s.wg.Add(1)
		go s.shardLoop(shard, ch)
	}

	<-s.ctx.Done()
	for _, stop := range s.shardStops {
		stop()
	}
	s.shardStops = nil
}

func (s *Service) initialScan() {
	defer log.RecoverPanic("subcheck initial scan")
	// Run one full check cycle at startup so behavior matches previous implementation.
	s.tryStartAllAutoRecordRooms()
}

func (s *Service) shardLoop(shard int, ch <-chan struct{}) {
	defer s.wg.Done()
	for {
		select {
		case <-ch:
			s.shardTick(shard)
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Service) shardTick(shard int) {
	defer log.RecoverPanic(fmt.Sprintf("subcheck shardLoop(%d)", shard))
	if s.jitterSecs > 0 {
		time.Sleep(time.Duration(rand.Intn(s.jitterSecs)) * time.Second)
	}
	if shard == 0 {
		s.maybeRescale()
	}
	s.scheduleMu.Lock()
	activeShards := s.shardCount
	s.scheduleMu.Unlock()
	if shard >= activeShards {
		return
	}
	s.tryStartShardAutoRecordRooms(shard, activeShards)
}

func (s *Service) tryStartAllAutoRecordRooms() {
	s.tryStartShardAutoRecordRooms(0, 1)
}

func needsLiveAction(cfg *subscribe.RoomConfig) bool {
	return cfg != nil && (cfg.Notify || cfg.AutoRecord)
}

func partitionShardRooms(rooms map[int]*subscribe.RoomConfig, shardIndex, shardCount int) (flaggedIDs, cachedIDs []int, shardRooms map[int]*subscribe.RoomConfig) {
	shardRooms = rooms
	if shardCount > 1 {
		shardRooms = fp.FilterByKey(rooms, func(roomID int) bool {
			return roomID%shardCount == shardIndex
		})
	}

	for roomID, cfg := range shardRooms {
		if needsLiveAction(cfg) {
			flaggedIDs = append(flaggedIDs, roomID)
		} else if cfg != nil {
			cachedIDs = append(cachedIDs, roomID)
		}
	}
	return flaggedIDs, cachedIDs, shardRooms
}

func (s *Service) tryStartShardAutoRecordRooms(shardIndex, shardCount int) {
	if shardCount <= 0 {
		shardCount = 1
	}

	rooms, err := s.subSvc.ListSubscribedRoomsWithConfig()
	if err != nil {
		log.Warnf("列出房间订阅失败：%v", err)
		return
	}

	flaggedIDs, cachedIDs, shardRooms := partitionShardRooms(rooms, shardIndex, shardCount)
	roomInfos := s.getNotifyRoomInfos(flaggedIDs)
	maps.Copy(roomInfos, s.getCachedRoomInfos(cachedIDs))

	// Stale room cleanup only needs one shard per cycle.
	if shardIndex == 0 {
		s.invalidateStaleRooms(rooms)
	}

	s.processRooms(shardRooms, roomInfos)
}

func (s *Service) processRooms(shardRooms map[int]*subscribe.RoomConfig, roomInfos map[int]*bilibili.LiveRoomInfoDetail) {
	for roomID, cfg := range shardRooms {
		info, ok := roomInfos[roomID]
		if !ok || info == nil {
			continue
		}
		isLive := info.LiveStatus == 1
		currentSessionKey := resolveLiveSessionKey(info)

		// 每輪無條件更新 live_status gauge（自愈設計：重啟後不需依賴開播事件），順帶更新 room_info
		s.m.SetLiveStatus(roomID, info.Uname, isLive)

		if !isLive || currentSessionKey == "" {
			if s.clearSessionState(roomID) {
				s.emitStreamEnded(info)
			}
			continue
		}

		retry, isRetry := s.autoStartRetry.Load(roomID)
		isRetry = isRetry && retry.sessionKey == currentSessionKey
		if isRetry && time.Now().Before(retry.dueAt) {
			continue // still backing off; retryLoop (or a later tick) retries once due
		}

		storedRec, loaded := s.sessionKeys.Load(roomID)
		sameSession := loaded && storedRec.SessionKey == currentSessionKey
		resumed := false
		if sameSession {
			if !s.resumeSameSession(roomID, cfg, s.recSvc.GetStatus(roomID)) {
				continue
			}
			resumed = true
			log.Infof("同场直播录制任务缺失，自动恢复录制 room=%d（%s）", roomID, info.Uname)
		}

		if !isRetry && !resumed {
			log.Debugf("new live session detected for room %d (%s), key: %s", roomID, info.Uname, currentSessionKey)
			s.m.LiveSessionDetected(roomID)
			s.emitStreamStarted(info)
		}

		state := notify.LiveStateLiveDetected
		markNow := true
		giveUp := false

		if cfg != nil && cfg.AutoRecord {
			status := s.recSvc.GetStatus(roomID)
			if status != recorder.Recording && status != recorder.Recovering {
				var autoRecordArgs []recorder.RecordStartOption
				switch {
				case cfg.RecordDurationMinutes == -1:
					autoRecordArgs = append(autoRecordArgs, recorder.WithDuration(0))
				case cfg.RecordDurationMinutes > 0:
					autoRecordArgs = append(autoRecordArgs, recorder.WithDuration(time.Duration(cfg.RecordDurationMinutes)*time.Minute))
				}
				streamOptions := streamOptionsFromRoomConfig(cfg)
				if len(streamOptions) > 0 {
					autoRecordArgs = append(autoRecordArgs, recorder.WithStreamOptions(streamOptions...))
				}
				if cfg.RecordDanmaku {
					autoRecordArgs = append(autoRecordArgs, recorder.WithRecordDanmaku(true))
				}
				if cfg.RecordSubtitle {
					autoRecordArgs = append(autoRecordArgs, recorder.WithRecordSubtitle(true))
				}
				if cfg.DeleteOldestOnLowDisk {
					autoRecordArgs = append(autoRecordArgs, recorder.WithDeleteOldestOnLowDisk(true))
				}

				err := s.recSvc.Start(roomID, autoRecordArgs...)
				switch {
				case startErrCompletesAutoStart(err):
					if isRetry {
						state = notify.LiveStateAutoRecordRetryStarted
					} else {
						state = notify.LiveStateAutoRecordStarted
					}
					log.Infof("已开始录制房间 %d（%s）", roomID, info.Uname)
				case errors.Is(err, recorder.ErrRecordingPending):
					// Another Start is still connecting; do not mark this live session done.
					markNow = false
				default:
					attempts := 1
					if isRetry {
						attempts = retry.attempts + 1
					}
					if isTransientAutoStartError(err) && attempts < maxAutoStartAttempts {
						if !isRetry {
							retry = autoStartRetry{sessionKey: currentSessionKey, delays: backoff.NewSequence(autoStartRetryDelays...)}
						}
						retry.attempts = attempts
						retry.dueAt = time.Now().Add(retry.delays.Next())
						s.autoStartRetry.Store(roomID, retry)
						markNow = false
					} else {
						giveUp = true // permanent failure or retries exhausted; stop this session
					}
					if !isRetry {
						state = notify.LiveStateAutoRecordFailed
					}
					log.Warnf("开始录制房间 %d 失败（%d/%d）：%v", roomID, attempts, maxAutoStartAttempts, err)
				}
			}
		}

		if cfg != nil && cfg.Notify && (!isRetry || state == notify.LiveStateAutoRecordRetryStarted) {
			s.notifySvc.PublishLiveState(roomID, info.Uname, info.Title, state)
		}
		if markNow {
			s.autoStartRetry.Delete(roomID)
			s.markSessionState(roomID, currentSessionKey)
			if giveUp {
				s.markStoppedByLogic(roomID)
			}
		}
	}
}

// retryLoop re-runs auto-start for rooms whose backoff has elapsed, so a failed
// start does not wait for the next full check cycle.
func (s *Service) retryLoop() {
	defer s.wg.Done()

	ticker := time.NewTicker(autoStartRetryTick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.retryTick()
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Service) retryTick() {
	defer log.RecoverPanic("subcheck retryLoop")
	s.retryDueRooms()
}

func (s *Service) retryDueRooms() {
	now := time.Now()
	due := make(map[int]*subscribe.RoomConfig)
	s.autoStartRetry.Range(func(roomID int, retry autoStartRetry) bool {
		if retry.dueAt.After(now) {
			return true
		}
		cfg, err := s.subSvc.GetConfig(roomID)
		if err != nil { // unsubscribed meanwhile
			s.autoStartRetry.Delete(roomID)
			return true
		}
		due[roomID] = cfg
		return true
	})
	if len(due) == 0 {
		return
	}

	s.processRooms(due, s.getNotifyRoomInfos(slices.Collect(maps.Keys(due))))

	// Rooms still due had no room info this round; wait the longest backoff instead of spinning.
	for roomID := range due {
		if retry, ok := s.autoStartRetry.Load(roomID); ok && !retry.dueAt.After(now) {
			retry.dueAt = time.Now().Add(autoStartRetryDelays[len(autoStartRetryDelays)-1])
			s.autoStartRetry.Store(roomID, retry)
		}
	}
}

// startErrCompletesAutoStart reports whether recorder.Start finished successfully
// for this auto-start attempt. ErrRecordingPending means a connect is still in flight.
func startErrCompletesAutoStart(err error) bool {
	if err == nil {
		return true
	}
	return errors.Is(err, recorder.ErrRecordingStarted) || errors.Is(err, recorder.ErrRecordRecovering)
}

func isTransientAutoStartError(err error) bool {
	if err == nil ||
		errors.Is(err, recorder.ErrRecordingStarted) ||
		errors.Is(err, recorder.ErrRecordRecovering) ||
		errors.Is(err, recorder.ErrRecordingPending) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, recorder.ErrRoomBanned) ||
		errors.Is(err, recorder.ErrRoomEncrypted) ||
		errors.Is(err, recorder.ErrInsufficientDiskSpace) {
		return false
	}
	return true
}

func streamOptionsFromRoomConfig(cfg *subscribe.RoomConfig) []bilibili.GetStreamURLsOption {
	if cfg == nil {
		return nil
	}

	var opts []bilibili.GetStreamURLsOption
	if cfg.Qn > 0 {
		qn := bilibili.Quality(cfg.Qn)
		if qn.IsValid() {
			opts = append(opts, bilibili.WithQn(qn))
		}
	}
	if cfg.OnlyAudio {
		opts = append(opts, bilibili.WithOnlyAudio(true))
	}
	if profiles, err := bilibili.NormalizeStreamProfiles(cfg.StreamProfiles); err == nil && len(profiles) > 0 {
		opts = append(opts, bilibili.WithProfiles(profiles...))
	}
	return opts
}

func (s *Service) markSessionState(roomID int, sessionKey string) {
	s.sessionKeys.Store(roomID, liveStateRecord{SessionKey: sessionKey})
	s.queuePersist(roomID)
}

// markStoppedByLogic marks the session as ended by application code, so a
// restart must not resume it. Memory only; the bucket write is queued.
func (s *Service) markStoppedByLogic(roomID int) {
	rec, ok := s.sessionKeys.Load(roomID)
	if !ok || rec.LastStopReason != "" {
		return
	}
	rec.LastStopReason = lastStopReasonStopped
	s.sessionKeys.Store(roomID, rec)
	s.queuePersist(roomID)
}

// resumeSameSession reports whether a still-live session whose session key is
// already recorded should be restarted. A session ended by application logic
// carries a stop reason and stays stopped.
func (s *Service) resumeSameSession(roomID int, cfg *subscribe.RoomConfig, status recorder.RecordStatus) bool {
	if cfg == nil || !cfg.AutoRecord {
		return false
	}
	if rec, ok := s.sessionKeys.Load(roomID); ok && rec.LastStopReason != "" {
		return false
	}
	return status != recorder.Recording && status != recorder.Recovering
}

func (s *Service) clearSessionState(roomID int) bool {
	s.autoStartRetry.Delete(roomID)
	_, loaded := s.sessionKeys.LoadAndDelete(roomID)
	if !loaded {
		return false
	}
	s.queuePersist(roomID)
	return true
}

func (s *Service) invalidateStaleRooms(rooms map[int]*subscribe.RoomConfig) {
	staleRooms := make([]int, 0)
	s.sessionKeys.Range(func(key int, value liveStateRecord) bool {
		if _, ok := rooms[key]; !ok {
			staleRooms = append(staleRooms, key)
		}
		return true
	})
	for _, roomID := range staleRooms {
		s.clearSessionState(roomID)
		s.m.UnregisterLiveRoom(roomID)
		log.Debugf("removed stale session state for room: %v", roomID)
	}
}

func (s *Service) getCachedRoomInfos(roomIDs []int) map[int]*bilibili.LiveRoomInfoDetail {
	out := make(map[int]*bilibili.LiveRoomInfoDetail, len(roomIDs))
	if len(roomIDs) == 0 {
		return out
	}
	infos, err := s.roomSvc.GetMultipleRoomInfos(roomIDs...)
	if err != nil {
		log.Warnf("读取房间信息缓存失败：%v", err)
		return out
	}
	for _, roomID := range roomIDs {
		if info, ok := infos[strconv.Itoa(roomID)]; ok && info != nil {
			out[roomID] = info
		}
	}
	return out
}

func (s *Service) getNotifyRoomInfos(liveCheckRoomIDs []int) map[int]*bilibili.LiveRoomInfoDetail {
	notifyRoomInfos := make(map[int]*bilibili.LiveRoomInfoDetail)

	if len(liveCheckRoomIDs) > 0 {
		infos, err := s.roomSvc.RefreshRoomInfos(liveCheckRoomIDs...)
		if err != nil {
			log.Warnf("强制刷新房间信息失败：%v，回退到逐房间检查", err)
			for _, roomID := range liveCheckRoomIDs {
				one, checkErr := s.roomSvc.RefreshRoomInfos(roomID)
				if checkErr != nil {
					log.Warnf("获取房间 %d 信息失败：%v", roomID, checkErr)
					continue
				}
				if info, ok := one[strconv.Itoa(roomID)]; ok {
					notifyRoomInfos[roomID] = info
				}
			}
		} else {
			for _, roomID := range liveCheckRoomIDs {
				if info, ok := infos[strconv.Itoa(roomID)]; ok && info != nil {
					notifyRoomInfos[roomID] = info
				}
			}
		}
	}

	return notifyRoomInfos
}

func resolveLiveSessionKey(info *bilibili.LiveRoomInfoDetail) string {
	if info == nil {
		return ""
	}
	if info.LiveIDStr != "" && info.LiveIDStr != "0" {
		return "live_id_str:" + info.LiveIDStr
	}
	if info.LiveID > 0 {
		return "live_id:" + strconv.FormatInt(info.LiveID, 10)
	}
	if info.LiveTime != "" && info.LiveTime != "0000-00-00 00:00:00" {
		return "live_time:" + info.LiveTime
	}
	return ""
}

// liveStateRecord is the persisted value of SubCheck_LiveStates for one room.
type liveStateRecord struct {
	SessionKey     string `json:"sessionKey"`
	LastStopReason string `json:"lastStopReason,omitempty"`
}

// parseLiveStateRecord decodes a bucket value. The second result is false when
// the value carries no usable session state.
func parseLiveStateRecord(v []byte) (liveStateRecord, bool) {
	if len(v) == 0 {
		return liveStateRecord{}, false
	}
	// TODO(deprecation): drop legacy [0]/[1] and plain session-key values after
	// one release that rewrites SubCheck_LiveStates to JSON on load.
	if len(v) == 1 && (v[0] == 0 || v[0] == 1) {
		return liveStateRecord{}, false
	}
	if v[0] == '{' {
		var rec liveStateRecord
		if err := json.Unmarshal(v, &rec); err != nil || rec.SessionKey == "" {
			return liveStateRecord{}, false
		}
		return rec, true
	}
	return liveStateRecord{SessionKey: string(v)}, true
}

func encodeLiveStateRecord(rec liveStateRecord) ([]byte, error) {
	return json.Marshal(rec)
}
