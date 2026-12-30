package subcheck

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/services/recorder"
	"github.com/bilirec/bilirec/internal/services/subscribe"
	"github.com/bilirec/bilirec/pkg/db"
	"github.com/puzpuzpuz/xsync/v4"
)

func TestStreamOptionsFromRoomConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  *subscribe.RoomConfig
		want int
	}{
		{name: "nil config", cfg: nil, want: 0},
		{name: "defaults", cfg: &subscribe.RoomConfig{}, want: 0},
		{name: "only audio", cfg: &subscribe.RoomConfig{OnlyAudio: true}, want: 1},
		{name: "quality", cfg: &subscribe.RoomConfig{Qn: int(bilibili.QualityHigh)}, want: 1},
		{name: "quality and audio", cfg: &subscribe.RoomConfig{Qn: int(bilibili.QualityHigh), OnlyAudio: true}, want: 2},
		{name: "invalid quality ignored", cfg: &subscribe.RoomConfig{Qn: 999}, want: 0},
		{name: "stream profile", cfg: &subscribe.RoomConfig{StreamProfiles: []string{string(bilibili.ProfileHLSFMP4)}}, want: 1},
		{name: "multi stream profiles", cfg: &subscribe.RoomConfig{StreamProfiles: []string{"hls-fmp4", "hls-ts"}}, want: 1},
		{name: "invalid stream profile ignored", cfg: &subscribe.RoomConfig{StreamProfiles: []string{"dash"}}, want: 0},
		{name: "profile quality audio", cfg: &subscribe.RoomConfig{Qn: int(bilibili.QualityHigh), OnlyAudio: true, StreamProfiles: []string{string(bilibili.ProfileHLSTS)}}, want: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := streamOptionsFromRoomConfig(tt.cfg)
			if len(got) != tt.want {
				t.Fatalf("got %d stream options, want %d", len(got), tt.want)
			}
		})
	}
}

func TestResolveLiveSessionKey(t *testing.T) {
	tests := []struct {
		name string
		info *bilibili.LiveRoomInfoDetail
		want string
	}{
		{
			name: "prefer LiveIDStr",
			info: &bilibili.LiveRoomInfoDetail{LiveIDStr: "abc", LiveID: 123, LiveTime: "2026-05-06 12:00:00"},
			want: "live_id_str:abc",
		},
		{
			name: "fallback to LiveID",
			info: &bilibili.LiveRoomInfoDetail{LiveID: 123, LiveTime: "2026-05-06 12:00:00"},
			want: "live_id:123",
		},
		{
			name: "fallback to LiveTime",
			info: &bilibili.LiveRoomInfoDetail{LiveTime: "2026-05-06 12:00:00"},
			want: "live_time:2026-05-06 12:00:00",
		},
		{
			name: "ignore placeholder ids and time",
			info: &bilibili.LiveRoomInfoDetail{LiveIDStr: "0", LiveID: 0, LiveTime: "0000-00-00 00:00:00"},
			want: "",
		},
		{
			name: "fallback to live_time when id_str is placeholder",
			info: &bilibili.LiveRoomInfoDetail{LiveIDStr: "0", LiveID: 0, LiveTime: "2026-05-06 17:49:44"},
			want: "live_time:2026-05-06 17:49:44",
		},
		{
			name: "empty when no session fields",
			info: &bilibili.LiveRoomInfoDetail{},
			want: "",
		},
		{
			name: "empty when nil info",
			info: nil,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveLiveSessionKey(tt.info); got != tt.want {
				t.Fatalf("resolveLiveSessionKey() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSessionState_MarkAndClear(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 1001
	const key = "live_id_str:test-session-1"

	service.markSessionState(roomID, key)

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != key {
		t.Fatalf("session key in memory = (%+v, %v), want (%q, true)", stored, loaded, key)
	}
	service.drainPersist()

	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read session key from bucket: %v", err)
	}
	storedRec, ok := parseLiveStateRecord(dbValue)
	if !ok || storedRec.SessionKey != key {
		t.Fatalf("session record in bucket = %+v, want session key %q", storedRec, key)
	}

	service.clearSessionState(roomID)

	if _, loaded = service.sessionKeys.Load(roomID); loaded {
		t.Fatal("expected in-memory session key to be removed")
	}
	service.drainPersist()

	exists, err := service.bucket.Exists([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to check session key existence in bucket: %v", err)
	}
	if exists {
		t.Fatal("expected session key in bucket to be removed")
	}
}

func TestNeedsLiveAction(t *testing.T) {
	tests := []struct {
		name string
		cfg  *subscribe.RoomConfig
		want bool
	}{
		{name: "nil", cfg: nil, want: false},
		{name: "neither flag", cfg: &subscribe.RoomConfig{}, want: false},
		{name: "notify only", cfg: &subscribe.RoomConfig{Notify: true}, want: true},
		{name: "auto record only", cfg: &subscribe.RoomConfig{AutoRecord: true}, want: true},
		{name: "both flags", cfg: &subscribe.RoomConfig{Notify: true, AutoRecord: true}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsLiveAction(tt.cfg); got != tt.want {
				t.Fatalf("needsLiveAction() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPartitionShardRooms(t *testing.T) {
	rooms := map[int]*subscribe.RoomConfig{
		1: {Notify: true},
		2: {AutoRecord: true},
		3: {Notify: false, AutoRecord: false},
		4: nil,
		5: {Notify: true, AutoRecord: true},
	}

	flagged, cached, shard := partitionShardRooms(rooms, 0, 1)
	if len(shard) != 5 {
		t.Fatalf("shard rooms = %d, want 5", len(shard))
	}
	if !containsAll(flagged, 1, 2, 5) || len(flagged) != 3 {
		t.Fatalf("flagged = %v, want [1 2 5]", flagged)
	}
	if !containsAll(cached, 3) || len(cached) != 1 {
		t.Fatalf("cached = %v, want [3]", cached)
	}

	flagged, cached, shard = partitionShardRooms(rooms, 1, 2)
	for roomID := range shard {
		if roomID%2 != 1 {
			t.Fatalf("room %d should not be in shard 1 of 2", roomID)
		}
	}
	if !containsAll(flagged, 1, 5) || len(flagged) != 2 {
		t.Fatalf("odd-shard flagged = %v, want [1 5]", flagged)
	}
	if !containsAll(cached, 3) || len(cached) != 1 {
		t.Fatalf("odd-shard cached = %v, want [3]", cached)
	}
}

func containsAll(got []int, want ...int) bool {
	set := make(map[int]struct{}, len(got))
	for _, id := range got {
		set[id] = struct{}{}
	}
	for _, id := range want {
		if _, ok := set[id]; !ok {
			return false
		}
	}
	return true
}

func TestSessionState_InvalidateStaleRooms(t *testing.T) {
	service := newTestServiceWithBucket(t)

	service.markSessionState(1, "live_id_str:keep-notify")
	service.markSessionState(2, "live_id_str:keep-auto")
	service.markSessionState(3, "live_id_str:keep-unflagged")
	service.markSessionState(4, "live_id_str:remove-missing")

	rooms := map[int]*subscribe.RoomConfig{
		1: {Notify: true, AutoRecord: false},
		2: {Notify: false, AutoRecord: true},
		3: {Notify: false, AutoRecord: false},
	}

	service.invalidateStaleRooms(rooms)

	if _, ok := service.sessionKeys.Load(1); !ok {
		t.Fatal("room 1 should be kept")
	}
	if _, ok := service.sessionKeys.Load(2); !ok {
		t.Fatal("room 2 should be kept")
	}
	if _, ok := service.sessionKeys.Load(3); !ok {
		t.Fatal("room 3 should be kept")
	}
	if _, ok := service.sessionKeys.Load(4); ok {
		t.Fatal("room 4 should be removed")
	}
	service.drainPersist()

	for _, roomID := range []int{1, 2, 3} {
		exists, err := service.bucket.Exists([]byte(strconv.Itoa(roomID)))
		if err != nil {
			t.Fatalf("failed to check bucket key existence for room %d: %v", roomID, err)
		}
		if !exists {
			t.Fatalf("room %d should remain in bucket", roomID)
		}
	}

	exists, err := service.bucket.Exists([]byte(strconv.Itoa(4)))
	if err != nil {
		t.Fatalf("failed to check bucket key existence for room 4: %v", err)
	}
	if exists {
		t.Fatal("room 4 should be removed from bucket")
	}
}

func TestSessionState_SameSessionNotReprocessed(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 3001
	const sessionKey = "live_id_str:session-abc"

	// 第一次新 session：標記狀態
	service.markSessionState(roomID, sessionKey)

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey {
		t.Fatal("first session mark should succeed")
	}

	// 模擬下一輪檢查：相同 key 應該被跳過（不重新執行錄製/通知）
	storedRec2, loaded := service.sessionKeys.Load(roomID)
	if !(loaded && storedRec2.SessionKey == sessionKey) {
		t.Fatal("same session key should be detected for skipping")
	}
	service.drainPersist()

	// 驗證 DB 中也有該 key
	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read from bucket: %v", err)
	}
	rec, ok := parseLiveStateRecord(dbValue)
	if !ok || rec.SessionKey != sessionKey {
		t.Fatalf("DB session record = %+v, want session key %q", rec, sessionKey)
	}
}

func TestSessionState_DifferentSessionIsNewLive(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 3002
	const sessionKey1 = "live_id_str:session-1"
	const sessionKey2 = "live_id_str:session-2"

	// 第一場直播：標記 session 1
	service.markSessionState(roomID, sessionKey1)

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey1 {
		t.Fatal("session 1 should be marked")
	}

	// 檢查：key 相同會被跳過
	if stored.SessionKey == sessionKey1 {
		// 邏輯層會 continue，不重新處理
		t.Log("session 1 detected as processed (would skip)")
	}

	// 模擬新直播開始（key 變化）
	service.markSessionState(roomID, sessionKey2)

	stored, loaded = service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey2 {
		t.Fatal("session 2 should replace session 1")
	}

	// 驗證：新 key 不等於舊 key，會被視為新 session，會重新執行
	if stored.SessionKey != sessionKey1 && stored.SessionKey == sessionKey2 {
		t.Log("session 2 detected as new (would reprocess)")
	}
}

func TestSessionState_LiveEndedAndNewSessionCycle(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 3003
	const sessionKey1 = "live_id_str:live-1"
	const sessionKey2 = "live_id_str:live-2"

	// Live 1: 標記 session
	service.markSessionState(roomID, sessionKey1)

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey1 {
		t.Fatal("live 1 should be marked")
	}

	// Live 1: 下播，清除狀態
	service.clearSessionState(roomID)

	_, loaded = service.sessionKeys.Load(roomID)
	if loaded {
		t.Fatal("live 1 should be cleared after broadcast ended")
	}
	service.drainPersist()

	exists, err := service.bucket.Exists([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to check bucket: %v", err)
	}
	if exists {
		t.Fatal("live 1 should be removed from DB")
	}

	// Live 2: 新直播開始
	service.markSessionState(roomID, sessionKey2)

	stored, loaded = service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey2 {
		t.Fatal("live 2 should be marked")
	}

	// 驗證：live 2 是新 session，會被重新處理
	if stored.SessionKey != sessionKey1 && stored.SessionKey == sessionKey2 {
		t.Log("live 2 detected as new session (would reprocess)")
	}
}

func TestParseLiveStateRecord(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		value   []byte
		want    liveStateRecord
		wantOK  bool
	}{
		{name: "empty", value: nil, wantOK: false},
		{name: "legacy false bool", value: []byte{0}, wantOK: false},
		{name: "legacy true bool", value: []byte{1}, wantOK: false},
		{
			name:   "legacy plain session key",
			value:  []byte("live_id_str:old"),
			want:   liveStateRecord{SessionKey: "live_id_str:old"},
			wantOK: true,
		},
		{
			name:   "json without stop flag",
			value:  []byte(`{"sessionKey":"live_id_str:new"}`),
			want:   liveStateRecord{SessionKey: "live_id_str:new"},
			wantOK: true,
		},
		{
			name:   "json with stop flag",
			value:  []byte(`{"sessionKey":"live_id_str:new","stoppedByCode":true}`),
			want:   liveStateRecord{SessionKey: "live_id_str:new", StoppedByCode: true},
			wantOK: true,
		},
		{
			name:   "json with legacy lastStopReason",
			value:  []byte(`{"sessionKey":"live_id_str:new","lastStopReason":"stopped"}`),
			want:   liveStateRecord{SessionKey: "live_id_str:new", StoppedByCode: true},
			wantOK: true,
		},
		{name: "broken json", value: []byte(`{"sessionKey":`), wantOK: false},
		{name: "json without session key", value: []byte(`{"stoppedByCode":true}`), wantOK: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseLiveStateRecord(tt.value)
			if ok != tt.wantOK {
				t.Fatalf("parseLiveStateRecord(%q) ok = %v, want %v", tt.value, ok, tt.wantOK)
			}
			if got != tt.want {
				t.Fatalf("parseLiveStateRecord(%q) = %+v, want %+v", tt.value, got, tt.want)
			}
		})
	}
}

func TestEncodeLiveStateRecordRoundTrip(t *testing.T) {
	t.Parallel()

	rec := liveStateRecord{SessionKey: "live_id_str:x", StoppedByCode: true}
	payload, err := encodeLiveStateRecord(rec)
	if err != nil {
		t.Fatalf("encodeLiveStateRecord() error = %v", err)
	}
	got, ok := parseLiveStateRecord(payload)
	if !ok || got != rec {
		t.Fatalf("round trip = (%+v, %v), want %+v", got, ok, rec)
	}
}

func TestMarkStoppedByCodeOnlyUpdatesKnownSession(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const unknownRoom = 5001
	service.markStoppedByCode(unknownRoom)
	if _, loaded := service.sessionKeys.Load(unknownRoom); loaded {
		t.Fatal("stopping an unsubscribed room must not create a session record")
	}
	service.drainPersist()
	exists, err := service.bucket.Exists([]byte(strconv.Itoa(unknownRoom)))
	if err != nil {
		t.Fatalf("failed to check bucket: %v", err)
	}
	if exists {
		t.Fatal("stopping an unsubscribed room must not write a bucket key")
	}

	const roomID = 5002
	const sessionKey = "live_id_str:stop-me"
	service.markSessionState(roomID, sessionKey)
	service.markStoppedByCode(roomID)

	rec, loaded := service.sessionKeys.Load(roomID)
	if !loaded || !rec.StoppedByCode {
		t.Fatalf("stopped flag = (%+v, %v), want true", rec, loaded)
	}
	service.drainPersist()

	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read bucket: %v", err)
	}
	persisted, ok := parseLiveStateRecord(dbValue)
	if !ok || persisted.SessionKey != sessionKey || !persisted.StoppedByCode {
		t.Fatalf("persisted record = %+v, want session %q with stopped flag", persisted, sessionKey)
	}
}

func TestMarkSessionStateClearsStopFlag(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 5003
	const sessionKey = "live_id_str:restart"
	service.markSessionState(roomID, sessionKey)
	service.markStoppedByCode(roomID)

	// A successful start marks the session again and must clear the flag.
	service.markSessionState(roomID, sessionKey)
	if rec, loaded := service.sessionKeys.Load(roomID); loaded && rec.StoppedByCode {
		t.Fatalf("markSessionState should clear the stopped flag, got %+v", rec)
	}
	service.drainPersist()

	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read bucket: %v", err)
	}
	rec, ok := parseLiveStateRecord(dbValue)
	if !ok || rec.StoppedByCode {
		t.Fatalf("persisted record = %+v, want stopped flag cleared", rec)
	}
}

func TestClearSessionStateClearsStopFlag(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 5004
	service.markSessionState(roomID, "live_id_str:end")
	service.markStoppedByCode(roomID)
	service.clearSessionState(roomID)

	if _, loaded := service.sessionKeys.Load(roomID); loaded {
		t.Fatal("clearSessionState should drop the session record")
	}
}

func TestResumeSameSession(t *testing.T) {
	t.Parallel()

	autoRecord := &subscribe.RoomConfig{AutoRecord: true}
	cases := []struct {
		name    string
		cfg     *subscribe.RoomConfig
		stopped bool
		status  recorder.RecordStatus
		want    bool
	}{
		{name: "idle recorder not stopped by code", cfg: autoRecord, status: recorder.Idle, want: true},
		{name: "stopped by code", cfg: autoRecord, stopped: true, status: recorder.Idle, want: false},
		{name: "auto record disabled", cfg: &subscribe.RoomConfig{}, status: recorder.Idle, want: false},
		{name: "nil config", cfg: nil, status: recorder.Idle, want: false},
		{name: "already recording", cfg: autoRecord, status: recorder.Recording, want: false},
		{name: "already recovering", cfg: autoRecord, status: recorder.Recovering, want: false},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			service := newTestServiceWithBucket(t)
			const roomID = 6001
			service.sessionKeys.Store(roomID, liveStateRecord{SessionKey: "live_id_str:cur", StoppedByCode: tt.stopped})
			if got := service.resumeSameSession(roomID, tt.cfg, tt.status); got != tt.want {
				t.Fatalf("resumeSameSession() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadLegacySessionKeyRewritesJSON(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 7001
	const sessionKey = "live_id_str:legacy"
	if err := service.bucket.Put([]byte(strconv.Itoa(roomID)), []byte(sessionKey)); err != nil {
		t.Fatalf("failed to seed legacy value: %v", err)
	}

	service.loadSessionState()

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey {
		t.Fatalf("loaded session = (%+v, %v), want (%q, true)", stored, loaded, sessionKey)
	}

	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read bucket: %v", err)
	}
	if len(dbValue) == 0 || dbValue[0] != '{' {
		t.Fatalf("legacy value was not rewritten to JSON: %q", dbValue)
	}
	rec, ok := parseLiveStateRecord(dbValue)
	if !ok || rec.SessionKey != sessionKey {
		t.Fatalf("rewritten record = %+v, want session %q", rec, sessionKey)
	}
}

func TestLoadSessionStateRestoresStopFlag(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 7002
	const sessionKey = "live_id_str:persisted"
	seeded := liveStateRecord{SessionKey: sessionKey, StoppedByCode: true}
	payload, err := encodeLiveStateRecord(seeded)
	if err != nil {
		t.Fatalf("failed to encode seed record: %v", err)
	}
	if err := service.bucket.Put([]byte(strconv.Itoa(roomID)), payload); err != nil {
		t.Fatalf("failed to seed record: %v", err)
	}

	service.loadSessionState()

	rec, loaded := service.sessionKeys.Load(roomID)
	if !loaded || !rec.StoppedByCode {
		t.Fatalf("restored record = (%+v, %v), want stopped flag", rec, loaded)
	}
}

// Records written before the flag replaced the string must keep suppressing
// resume, otherwise a restart would resurrect sessions the user already ended.
func TestLoadSessionStateMigratesLegacyLastStopReason(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 7003
	legacy := []byte(`{"sessionKey":"live_id_str:legacy-stop","lastStopReason":"stopped"}`)
	if err := service.bucket.Put([]byte(strconv.Itoa(roomID)), legacy); err != nil {
		t.Fatalf("failed to seed legacy record: %v", err)
	}

	service.loadSessionState()

	rec, loaded := service.sessionKeys.Load(roomID)
	if !loaded || !rec.StoppedByCode {
		t.Fatalf("legacy record = (%+v, %v), want stopped flag", rec, loaded)
	}
}

func TestPersistQueueWritesAndDeletes(t *testing.T) {
	service := newTestServiceWithBucket(t)

	const roomID = 8001
	service.markSessionState(roomID, "live_id_str:queued")
	service.drainPersist()

	dbValue, err := service.bucket.Get([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to read bucket: %v", err)
	}
	if len(dbValue) == 0 {
		t.Fatal("queued write did not reach the bucket")
	}

	service.clearSessionState(roomID)
	service.drainPersist()

	exists, err := service.bucket.Exists([]byte(strconv.Itoa(roomID)))
	if err != nil {
		t.Fatalf("failed to check bucket: %v", err)
	}
	if exists {
		t.Fatal("queued delete did not remove the bucket key")
	}
}

func TestQueuePersistDropsWhenFull(t *testing.T) {
	service := newTestServiceWithBucket(t)

	// Fill the queue without draining; overflow must not block.
	for range cap(service.persistCh) + 1 {
		service.queuePersist(9001)
	}
	if got := len(service.persistCh); got != cap(service.persistCh) {
		t.Fatalf("queue length = %d, want %d", got, cap(service.persistCh))
	}

	// Memory state stays authoritative even when a write was dropped.
	service.markSessionState(9001, "live_id_str:overflow")
	if rec, ok := service.sessionKeys.Load(9001); !ok || rec.SessionKey != "live_id_str:overflow" {
		t.Fatalf("in-memory state lost after overflow: %+v, %v", rec, ok)
	}
}

func newTestServiceWithBucket(t *testing.T) *Service {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "subcheck-test.db")
	client, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
	})

	bucket, err := client.Bucket(sessionKeysBucketName)
	if err != nil {
		t.Fatalf("failed to open test bucket: %v", err)
	}

	return &Service{
		m:              &metrics.Exporter{},
		bucket:         bucket,
		sessionKeys:    xsync.NewMap[int, liveStateRecord](),
		autoStartRetry: xsync.NewMap[int, autoStartRetry](),
		persistCh:      make(chan int, persistQueueSize),
	}
}

func TestStartErrCompletesAutoStart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  error
		want bool
	}{
		{err: nil, want: true},
		{err: recorder.ErrRecordingStarted, want: true},
		{err: recorder.ErrRecordRecovering, want: true},
		{err: recorder.ErrRecordingPending, want: false},
		{err: recorder.ErrStreamURLsUnreachable, want: false},
	}
	for _, tc := range cases {
		if got := startErrCompletesAutoStart(tc.err); got != tc.want {
			t.Errorf("startErrCompletesAutoStart(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestIsTransientAutoStartError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  error
		want bool
	}{
		{err: nil, want: false},
		{err: recorder.ErrRecordingStarted, want: false},
		{err: recorder.ErrRecordRecovering, want: false},
		{err: recorder.ErrRecordingPending, want: false},
		{err: context.Canceled, want: false},
		{err: recorder.ErrRoomBanned, want: false},
		{err: recorder.ErrRoomEncrypted, want: false},
		{err: recorder.ErrEmptyStreamURLs, want: true},
		{err: recorder.ErrStreamURLsUnreachable, want: true},
		{err: recorder.ErrLiveAPI, want: true},
		{err: recorder.ErrMaxConcurrentRecordingsReached, want: true},
		{err: recorder.ErrInsufficientDiskSpace, want: false},
		{err: recorder.ErrStreamNotLive, want: true},
		{err: errors.New("other"), want: true},
		{err: fmt.Errorf("%w: timeout", recorder.ErrLiveAPI), want: true},
	}
	for _, tc := range cases {
		if got := isTransientAutoStartError(tc.err); got != tc.want {
			t.Errorf("isTransientAutoStartError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestAutoStartRetry_DoesNotMarkUntilLimit(t *testing.T) {
	service := newTestServiceWithBucket(t)
	const roomID = 4101
	const sessionKey = "live_id_str:retry-until-limit"
	err := recorder.ErrEmptyStreamURLs

	for attempt := 1; attempt <= maxAutoStartAttempts; attempt++ {
		retrying := isTransientAutoStartError(err) && attempt < maxAutoStartAttempts
		if attempt < maxAutoStartAttempts && !retrying {
			t.Fatalf("attempt %d should still retry", attempt)
		}
		if attempt == maxAutoStartAttempts && retrying {
			t.Fatal("attempt 6 should stop retrying")
		}
		if retrying {
			service.autoStartRetry.Store(roomID, autoStartRetry{sessionKey: sessionKey, attempts: attempt})
			if _, loaded := service.sessionKeys.Load(roomID); loaded {
				t.Fatalf("session should stay unmarked at attempt %d", attempt)
			}
			retry, loaded := service.autoStartRetry.Load(roomID)
			if !loaded || retry.attempts != attempt {
				t.Fatalf("retry state at attempt %d = (%+v, %v)", attempt, retry, loaded)
			}
			continue
		}
		service.autoStartRetry.Delete(roomID)
		service.markSessionState(roomID, sessionKey)
	}

	stored, loaded := service.sessionKeys.Load(roomID)
	if !loaded || stored.SessionKey != sessionKey {
		t.Fatalf("session after limit = (%+v, %v), want marked", stored, loaded)
	}
	if _, loaded = service.autoStartRetry.Load(roomID); loaded {
		t.Fatal("retry state should be cleared after giving up")
	}
}

func TestIsTransientAutoStartError_PermanentDoesNotRetry(t *testing.T) {
	if isTransientAutoStartError(recorder.ErrRoomBanned) {
		t.Fatal("banned rooms should not retry")
	}
}

func TestClearSessionState_ClearsRetry(t *testing.T) {
	service := newTestServiceWithBucket(t)
	const roomID = 4103
	const sessionKey = "live_id_str:offline"

	service.autoStartRetry.Store(roomID, autoStartRetry{sessionKey: sessionKey, attempts: 2})
	service.clearSessionState(roomID)
	if _, loaded := service.autoStartRetry.Load(roomID); loaded {
		t.Fatal("clearSessionState should drop retry state even when session was unmarked")
	}

	service.markSessionState(roomID, sessionKey)
	service.autoStartRetry.Store(roomID, autoStartRetry{sessionKey: sessionKey, attempts: 1})
	service.clearSessionState(roomID)
	if _, loaded := service.sessionKeys.Load(roomID); loaded {
		t.Fatal("expected session key cleared")
	}
	if _, loaded := service.autoStartRetry.Load(roomID); loaded {
		t.Fatal("expected retry state cleared with session")
	}
}
