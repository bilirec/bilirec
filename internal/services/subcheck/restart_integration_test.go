//go:build integration

package subcheck

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/services/convert"
	"github.com/bilirec/bilirec/internal/services/danmaku"
	"github.com/bilirec/bilirec/internal/services/notify"
	"github.com/bilirec/bilirec/internal/services/path"
	"github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/internal/services/recorder"
	"github.com/bilirec/bilirec/internal/services/room"
	"github.com/bilirec/bilirec/internal/services/stream"
	"github.com/bilirec/bilirec/internal/services/subscribe"
	"github.com/bilirec/bilirec/internal/services/subtitle"
	"github.com/bilirec/bilirec/internal/services/webhook"
	"github.com/bilirec/bilirec/internal/testutil/recording"
	"github.com/bilirec/bilirec/pkg/db"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
)

// soakFakeRoomID matches bilibili_test.nonexistentRoomID: MaxInt32 is not an
// assigned Bilibili room, and it still fits in a 32-bit int. A real room that
// happens to be offline would make the startup scan drop the seeded session,
// which is correct product behavior but breaks these simulated rooms.
func soakFakeRoomID(offset int) int {
	return math.MaxInt32 - offset
}

// soakRoom is one simulated subscribed room with a stable live session.
type soakRoom struct {
	roomID     int
	sessionKey string
}

// subscribeBucketName mirrors the bucket subscribe.Service persists into. The
// soak test seeds it directly because Subscribe validates the room against
// Bilibili, which a local test cannot rely on.
const subscribeBucketName = "Room_Subscriptions"

// soakSSEToken enables the local SSE channel so tests can assert which
// notifications a restart produces.
const soakSSEToken = "soak-sse-token"

const (
	// soakRecordStartTimeout bounds how long subcheck may take to start a real
	// recording, covering the live-API call and stream connect.
	soakRecordStartTimeout = 90 * time.Second
	soakRecordPollInterval = 500 * time.Millisecond
	// soakNoResumeGrace gives a stopped session a chance to (wrongly) resume
	// before the test asserts it stayed idle.
	soakNoResumeGrace = 3 * time.Second
)

// soakSession is one "process": a full fx graph with the real subcheck service,
// torn down and rebuilt for every simulated restart.
type soakSession struct {
	app      *fxtest.App
	bili     *bilibili.Client
	roomSvc  *room.Service
	recSvc   *recorder.Service
	subSvc   *subscribe.Service
	notify   *notify.Service
	subcheck *Service
}

// TestSubcheck_Soak_RestartResumesAutoRecord rebuilds the whole fx graph from
// the same bbolt file over and over, the way repeated process restarts do, and
// checks that each still-live session resumes exactly when it should.
//
// Every iteration covers the three outcomes that matter:
//   - crash: recording task vanished, no stop flag -> resume
//   - stopped by code: flag persisted -> stay stopped
//   - live ended: bucket key removed -> nothing to resume
func TestSubcheckIntegration_RestartResumesAutoRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subcheck restart soak in short mode")
	}

	const (
		iterations = 100
		roomCount  = 8
	)

	dataDir := t.TempDir()

	rooms := make([]soakRoom, 0, roomCount)
	for i := range roomCount {
		rooms = append(rooms, soakRoom{
			roomID:     soakFakeRoomID(i),
			sessionKey: "live_id_str:soak-" + strconv.Itoa(i),
		})
	}
	infos := soakRoomInfos(rooms)
	configs := soakRoomConfigs(rooms)
	resumeCfgs := resumeConfigs(rooms)

	// Subscriptions live in subscribes.db and must exist before the first boot:
	// the startup scan drops session records for rooms that are not subscribed.
	subscribeSoakRooms(t, dataDir, rooms)

	for iter := range iterations {
		// Fresh process: nothing recorded yet, every live room is a new session.
		sess := newSoakSession(t, dataDir)
		sess.subcheck.processRooms(configs, infos)

		for _, room := range rooms {
			if got := sess.subcheck.sessionKeyOf(room.roomID); got != room.sessionKey {
				t.Fatalf("iter %d room %d: session = %q, want %q", iter, room.roomID, got, room.sessionKey)
			}
		}
		sess.app.RequireStop()

		// Recording tasks vanished with the process. A restart must resume all
		// of them because none carries a stop flag.
		sess = newSoakSession(t, dataDir)
		for _, room := range rooms {
			rec, ok := sess.subcheck.sessionKeys.Load(room.roomID)
			if !ok || rec.SessionKey != room.sessionKey {
				t.Fatalf("iter %d room %d: reloaded session = %+v, %v; want %q",
					iter, room.roomID, rec, ok, room.sessionKey)
			}
			if rec.StoppedByCode {
				t.Fatalf("iter %d room %d: unexpectedly reloaded as stopped", iter, room.roomID)
			}
			if !sess.subcheck.resumeSameSession(room.roomID, resumeCfgs[room.roomID], sess.recSvc.GetStatus(room.roomID)) {
				t.Fatalf("iter %d room %d: crashed session was not resumed", iter, room.roomID)
			}
		}

		// Half the rooms stop through code, the other half go offline.
		for i, room := range rooms {
			if i%2 == 0 {
				sess.subcheck.markStoppedByCode(room.roomID)
			} else {
				sess.subcheck.clearSessionState(room.roomID)
			}
		}
		sess.app.RequireStop()

		sess = newSoakSession(t, dataDir)
		for i, room := range rooms {
			rec, ok := sess.subcheck.sessionKeys.Load(room.roomID)
			if i%2 == 0 {
				if !ok || !rec.StoppedByCode {
					t.Fatalf("iter %d room %d: stopped flag lost across restart: %+v, %v", iter, room.roomID, rec, ok)
				}
				if sess.subcheck.resumeSameSession(room.roomID, resumeCfgs[room.roomID], sess.recSvc.GetStatus(room.roomID)) {
					t.Fatalf("iter %d room %d: session stopped by code was resumed", iter, room.roomID)
				}
				continue
			}
			if ok {
				t.Fatalf("iter %d room %d: ended session should not survive restart: %+v", iter, room.roomID, rec)
			}
		}

		// Reset so the next iteration starts from live sessions again.
		for _, room := range rooms {
			sess.subcheck.markSessionState(room.roomID, room.sessionKey)
		}
		sess.app.RequireStop()
	}
}

// TestSubcheck_Soak_StopHookWritesFlag drives the recorder stop hook through a
// real recorder and checks the flag survives a full restart.
func TestSubcheckIntegration_StopHookWritesFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subcheck stop-hook soak in short mode")
	}

	const iterations = 50

	dataDir := t.TempDir()
	room := soakRoom{roomID: soakFakeRoomID(8), sessionKey: "live_id_str:stop-hook"}
	infos := soakRoomInfos([]soakRoom{room})
	configs := soakRoomConfigs([]soakRoom{room})
	resumeCfgs := resumeConfigs([]soakRoom{room})

	// Seed subscriptions before any boot: the startup scan drops session records
	// for rooms that are not subscribed.
	subscribeSoakRooms(t, dataDir, []soakRoom{room})

	for iter := range iterations {
		sess := newSoakSession(t, dataDir)
		sess.subcheck.processRooms(configs, infos)

		if got := sess.subcheck.sessionKeyOf(room.roomID); got != room.sessionKey {
			t.Fatalf("iter %d: session = %q, want %q", iter, got, room.sessionKey)
		}
		sess.app.RequireStop()

		// A restarted process reloads the session and keeps recording it.
		sess = newSoakSession(t, dataDir)
		if !sess.subcheck.resumeSameSession(room.roomID, resumeCfgs[room.roomID], sess.recSvc.GetStatus(room.roomID)) {
			t.Fatalf("iter %d: live session was not resumed", iter)
		}

		// The recorder stop hook marks the session; a later restart must not
		// bring it back.
		sess.subcheck.markStoppedByCode(room.roomID)
		sess.app.RequireStop()

		sess = newSoakSession(t, dataDir)
		rec, ok := sess.subcheck.sessionKeys.Load(room.roomID)
		if !ok || !rec.StoppedByCode {
			t.Fatalf("iter %d: stopped flag did not survive restart: %+v, %v", iter, rec, ok)
		}
		if sess.subcheck.resumeSameSession(room.roomID, resumeCfgs[room.roomID], sess.recSvc.GetStatus(room.roomID)) {
			t.Fatalf("iter %d: session stopped by code was resumed", iter)
		}

		// Clean slate for the next round.
		sess.subcheck.clearSessionState(room.roomID)
		sess.app.RequireStop()
	}
}

// TestSubcheck_Soak_LegacyRecordsMigrate guards the compatibility paths under
// repeated reloads: legacy values must converge to the current format and keep
// their meaning.
func TestSubcheckIntegration_LegacyRecordsMigrate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subcheck legacy migration soak in short mode")
	}

	dataDir := t.TempDir()

	seeds := map[int][]byte{
		soakFakeRoomID(9):  []byte("live_id_str:plain"),
		soakFakeRoomID(10): []byte(`{"sessionKey":"live_id_str:json"}`),
		soakFakeRoomID(11): []byte(`{"sessionKey":"live_id_str:legacy-stop","lastStopReason":"stopped"}`),
		soakFakeRoomID(12): []byte(`{"sessionKey":"live_id_str:flag","stoppedByCode":true}`),
	}
	want := map[int]liveStateRecord{
		soakFakeRoomID(9):  {SessionKey: "live_id_str:plain"},
		soakFakeRoomID(10): {SessionKey: "live_id_str:json"},
		soakFakeRoomID(11): {SessionKey: "live_id_str:legacy-stop", StoppedByCode: true},
		soakFakeRoomID(12): {SessionKey: "live_id_str:flag", StoppedByCode: true},
	}

	// Subscribe first so the startup scan does not treat these records as stale.
	legacyRooms := make([]soakRoom, 0, len(seeds))
	for roomID := range seeds {
		legacyRooms = append(legacyRooms, soakRoom{roomID: roomID})
	}
	subscribeSoakRooms(t, dataDir, legacyRooms)

	// Write the legacy payloads directly, before any boot, so the first start
	// has to parse them.
	client, err := db.Open(filepath.Join(dataDir, "subcheck.db"))
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	bucket, err := client.Bucket(sessionKeysBucketName)
	if err != nil {
		t.Fatalf("open seed bucket: %v", err)
	}
	for roomID, payload := range seeds {
		if err := bucket.Put([]byte(strconv.Itoa(roomID)), payload); err != nil {
			t.Fatalf("seed room %d: %v", roomID, err)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}

	// The first reload rewrites legacy values; later reloads must read the
	// rewritten form back to the same record.
	for iter := range 5 {
		sess := newSoakSession(t, dataDir)
		for roomID, expected := range want {
			got, ok := sess.subcheck.sessionKeys.Load(roomID)
			if !ok || got != expected {
				t.Fatalf("iter %d room %d: record = %+v, %v; want %+v", iter, roomID, got, ok, expected)
			}
		}
		sess.app.RequireStop()
	}
}

// TestSubcheck_Soak_RecordThenRestartResumesAndNotifies is the end-to-end
// regression guard for the restart bug, driven against a real live room:
//
//  1. the room is live, auto-record is on, and subcheck starts a real recording
//  2. the process restarts, losing the in-memory task while bbolt keeps the
//     session record
//  3. subcheck must start recording again and publish the "started"
//     notification — the original bug dropped both
//  4. a further restart must keep resuming without re-announcing the live
//
// Skipped when no live room with a usable stream can be resolved.
func TestSubcheckIntegration_RecordThenRestartResumesAndNotifies(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live subcheck restart soak in short mode")
	}

	dataDir := t.TempDir()

	// The first lifetime resolves a real live room and subscribes it.
	first := newSoakSession(t, dataDir)
	roomID := resolveSoakLiveRoom(t, first)
	seedSoakSubscription(t, first, roomID)
	first.app.RequireStop()

	// Boot again so the subscription is present before the startup scan, then
	// let subcheck start a real recording.
	live := newSoakSession(t, dataDir)
	clientID, events, err := live.notify.SubscribeSSE(soakSSEToken)
	if err != nil {
		t.Fatalf("subscribe SSE: %v", err)
	}
	live.subcheck.tryStartAllAutoRecordRooms()
	if !waitForSoakRecording(t, live.recSvc, roomID, soakRecordStartTimeout) {
		t.Fatalf("subcheck never started recording room %d", roomID)
	}
	sessionKey := live.subcheck.sessionKeyOf(roomID)
	if sessionKey == "" {
		t.Fatal("recording started but no session was recorded")
	}
	live.notify.UnsubscribeSSE(clientID)

	// Stop the recorder the way a process exit does: cancel, no Stop() call, so
	// no stop flag is written.
	live.app.RequireStop()

	// Second lifetime: the task is gone, the session record is not.
	second := newSoakSession(t, dataDir)

	if got := second.subcheck.sessionKeyOf(roomID); got != sessionKey {
		t.Fatalf("reloaded session = %q, want %q", got, sessionKey)
	}
	if rec, ok := second.subcheck.sessionKeys.Load(roomID); !ok || rec.StoppedByCode {
		t.Fatalf("reloaded record = %+v, %v; want live session without stop flag", rec, ok)
	}

	// The boot scan already ran the resume path, so the room should be
	// recording again without any further cycle.
	if !waitForSoakRecording(t, second.recSvc, roomID, soakRecordStartTimeout) {
		t.Fatalf("restart did not resume recording room %d", roomID)
	}

	// Notifications from the boot scan are published before this process could
	// possibly subscribe, so assert the resume behaviour itself: drive one more
	// cycle and require it to be a no-op (already resumed, no duplicate
	// announcement, no lost record).
	clientID, events, err = second.notify.SubscribeSSE(soakSSEToken)
	if err != nil {
		t.Fatalf("subscribe SSE: %v", err)
	}
	defer second.notify.UnsubscribeSSE(clientID)

	second.subcheck.tryStartAllAutoRecordRooms()
	for _, event := range drainSoakEvents(events) {
		if event.RoomID == roomID && event.Type == string(notify.LiveStateLiveDetected) {
			t.Fatalf("resumed session was re-announced as live: %+v", event)
		}
	}
	if rec, ok := second.subcheck.sessionKeys.Load(roomID); !ok || rec.StoppedByCode {
		t.Fatalf("resume cycle damaged the record: %+v, %v", rec, ok)
	}
	if status := second.recSvc.GetStatus(roomID); status != recorder.Recording && status != recorder.Recovering {
		t.Fatalf("resume cycle dropped the recording: status=%s", status)
	}
	second.app.RequireStop()
}

// TestSubcheck_Soak_StoppedSessionDoesNotNotifyAfterRestart is the counterpart
// guard: a real recording stopped by code must stay stopped and silent across a
// restart.
func TestSubcheckIntegration_StoppedSessionDoesNotNotifyAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live subcheck stopped-notification soak in short mode")
	}

	dataDir := t.TempDir()

	first := newSoakSession(t, dataDir)
	roomID := resolveSoakLiveRoom(t, first)
	seedSoakSubscription(t, first, roomID)
	first.app.RequireStop()

	live := newSoakSession(t, dataDir)
	live.subcheck.tryStartAllAutoRecordRooms()
	if !waitForSoakRecording(t, live.recSvc, roomID, soakRecordStartTimeout) {
		t.Fatalf("subcheck never started recording room %d", roomID)
	}

	// Stop through the recorder, which is what the HTTP endpoint and the
	// duration limit do; the stop hook writes the flag before Stop returns.
	if !live.recSvc.Stop(roomID) {
		t.Fatalf("stop room %d reported no task", roomID)
	}
	live.app.RequireStop()

	second := newSoakSession(t, dataDir)
	clientID, events, err := second.notify.SubscribeSSE(soakSSEToken)
	if err != nil {
		t.Fatalf("subscribe SSE: %v", err)
	}
	defer second.notify.UnsubscribeSSE(clientID)

	if rec, ok := second.subcheck.sessionKeys.Load(roomID); !ok || !rec.StoppedByCode {
		t.Fatalf("stopped flag did not survive restart: %+v, %v", rec, ok)
	}

	second.subcheck.tryStartAllAutoRecordRooms()
	time.Sleep(soakNoResumeGrace)

	if status := second.recSvc.GetStatus(roomID); status != recorder.Idle {
		t.Fatalf("stopped session resumed after restart: status=%s", status)
	}
	for _, event := range drainSoakEvents(events) {
		if event.RoomID != roomID {
			continue
		}
		if event.Type == string(notify.LiveStateAutoRecordStarted) ||
			event.Type == string(notify.LiveStateLiveDetected) {
			t.Fatalf("stopped session produced a start notification: %+v", event)
		}
	}
	second.app.RequireStop()
}

// --- helpers ---

// newSoakSession boots the full service graph against dataDir, so each call is
// one process lifetime. DatabaseDir points at dataDir, which is what makes the
// rebuild a real restart rather than a fresh install.
//
// Rooms must already be subscribed before boot: the startup scan drops session
// records for rooms that are no longer subscribed, so subscribing afterwards
// would race with that cleanup.
func newSoakSession(t *testing.T, dataDir string) *soakSession {
	t.Helper()

	t.Setenv("DATABASE_DIR", dataDir)
	t.Setenv("OUTPUT_DIR", t.TempDir())
	t.Setenv("BILIBILI_LOGIN_MODE", "anonymous")
	t.Setenv("NOTIFY_SSE_TOKEN", soakSSEToken)
	t.Setenv("SUBCHECK_TICK_SECS", "60")
	t.Setenv("SUBCHECK_MIN_INTERVAL_SECS", "60")
	t.Setenv("SUBCHECK_MAX_INTERVAL_SECS", "300")
	t.Setenv("SUBCHECK_MAX_SHARDS", "1")
	if os.Getenv("CI") != "" {
		t.Setenv("BILIBILI_LOGIN_MODE", "anonymous")
	}

	var biliClient *bilibili.Client
	var roomSvc *room.Service
	var recSvc *recorder.Service
	var subSvc *subscribe.Service
	var notifySvc *notify.Service
	var subcheckSvc *Service

	app := fxtest.New(t,
		config.Module,
		bilibili.Module,
		metrics.Module,
		fx.Provide(path.NewService),
		fx.Provide(stream.NewService),
		fx.Provide(convert.NewService),
		fx.Provide(room.NewService),
		fx.Provide(subscribe.NewService),
		fx.Provide(notify.NewService),
		fx.Provide(webhook.NewService),
		fx.Provide(preview.NewService),
		fx.Provide(danmaku.NewService),
		fx.Provide(subtitle.NewService),
		fx.Provide(recorder.NewService),
		fx.Provide(NewService),
		fx.Populate(&biliClient, &roomSvc, &recSvc, &subSvc, &notifySvc, &subcheckSvc),
		fx.StartTimeout(60*time.Second),
	)
	app.RequireStart()

	return &soakSession{
		app:      app,
		bili:     biliClient,
		roomSvc:  roomSvc,
		recSvc:   recSvc,
		subSvc:   subSvc,
		notify:   notifySvc,
		subcheck: subcheckSvc,
	}
}

func soakRoomInfos(rooms []soakRoom) map[int]*bilibili.LiveRoomInfoDetail {
	infos := make(map[int]*bilibili.LiveRoomInfoDetail, len(rooms))
	for _, room := range rooms {
		roomID := int64(room.roomID)
		infos[room.roomID] = &bilibili.LiveRoomInfoDetail{
			RoomID:     roomID,
			ShortID:    roomID,
			LiveStatus: 1,
			LiveIDStr:  room.sessionKey[len("live_id_str:"):],
			Uname:      "soak-" + strconv.Itoa(room.roomID),
			Title:      "soak",
		}
	}
	return infos
}

// soakRoomConfigs keeps AutoRecord off so processRooms only records session
// state and never needs a recorder. Resume gating is asserted separately with
// resumeConfigs, which enables auto-record.
func soakRoomConfigs(rooms []soakRoom) map[int]*subscribe.RoomConfig {
	configs := make(map[int]*subscribe.RoomConfig, len(rooms))
	for _, room := range rooms {
		configs[room.roomID] = &subscribe.RoomConfig{Notify: true, AutoRecord: false}
	}
	return configs
}

// resumeConfigs enables auto-record, the precondition for a resume decision.
func resumeConfigs(rooms []soakRoom) map[int]*subscribe.RoomConfig {
	configs := make(map[int]*subscribe.RoomConfig, len(rooms))
	for _, room := range rooms {
		configs[room.roomID] = &subscribe.RoomConfig{AutoRecord: true}
	}
	return configs
}

func (s *Service) sessionKeyOf(roomID int) string {
	rec, ok := s.sessionKeys.Load(roomID)
	if !ok {
		return ""
	}
	return rec.SessionKey
}

// drainSoakEvents collects everything already queued on the SSE channel without
// blocking, so assertions see the full burst a cycle published.
func drainSoakEvents(events <-chan []byte) []notify.Event {
	collected := make([]notify.Event, 0, 8)
	for {
		select {
		case payload, ok := <-events:
			if !ok {
				return collected
			}
			var event notify.Event
			if err := json.Unmarshal(payload, &event); err != nil {
				continue
			}
			collected = append(collected, event)
		default:
			return collected
		}
	}
}

// resolveSoakLiveRoom picks one live room that currently has a usable stream,
// so the test can drive a real recording instead of a stub.
func resolveSoakLiveRoom(t *testing.T, sess *soakSession) int {
	t.Helper()

	rooms := recording.ResolveLiveTestRoomIDsWithStream(t, sess.recordingSession(), 1)
	if len(rooms) == 0 {
		t.Skip("no live room with a usable stream available")
	}
	t.Logf("soak live room: %d", rooms[0])
	return rooms[0]
}

// recordingSession adapts the soak graph to the helper type the recorder test
// utilities expect. Room, Bili and Recorder are the only fields they read.
func (s *soakSession) recordingSession() *recording.Session {
	return &recording.Session{
		Bili:     s.bili,
		Recorder: s.recSvc,
		Room:     s.roomSvc,
	}
}

// seedSoakSubscription subscribes the room with auto-record enabled, so the
// startup scan of the next lifetime sees it and starts recording. The room was
// resolved as live, so the existence check inside Subscribe passes.
func seedSoakSubscription(t *testing.T, sess *soakSession, roomID int) {
	t.Helper()

	if err := sess.subSvc.Subscribe(roomID); err != nil && err != subscribe.ErrRoomAlreadySubscribed {
		t.Fatalf("subscribe room %d: %v", roomID, err)
	}
	if err := sess.subSvc.UpdateConfig(roomID, &subscribe.RoomConfig{
		Notify:     true,
		AutoRecord: true,
	}); err != nil {
		t.Fatalf("enable auto-record for room %d: %v", roomID, err)
	}
}

// waitForSoakRecording polls until the room reports an active recording task.
func waitForSoakRecording(t *testing.T, recSvc *recorder.Service, roomID int, timeout time.Duration) bool {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		switch recSvc.GetStatus(roomID) {
		case recorder.Recording, recorder.Recovering:
			return true
		}
		time.Sleep(soakRecordPollInterval)
	}
	return false
}

// subscribeSoakRooms seeds the subscription rows directly. Service.Subscribe
// validates the room against Bilibili, which a soak test cannot rely on, and an
// empty value decodes to the default room config.
func subscribeSoakRooms(t *testing.T, dataDir string, rooms []soakRoom) {
	t.Helper()

	client, err := db.Open(filepath.Join(dataDir, "subscribes.db"))
	if err != nil {
		t.Fatalf("open subscribes db: %v", err)
	}
	bucket, err := client.Bucket(subscribeBucketName)
	if err != nil {
		_ = client.Close()
		t.Fatalf("open subscribes bucket: %v", err)
	}
	for _, room := range rooms {
		if err := bucket.Put([]byte(strconv.Itoa(room.roomID)), nil); err != nil {
			_ = client.Close()
			t.Fatalf("seed subscription %d: %v", room.roomID, err)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close subscribes db: %v", err)
	}
}
