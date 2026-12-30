package recorder

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/pkg/backoff"
)

func TestStopNotifiesHooks(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	var gotRoom atomic.Int32
	r.RegisterStopHook(func(roomID int) {
		calls.Add(1)
		gotRoom.Store(int32(roomID))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	info := &Info{
		ctx:     ctx,
		cancel:  cancel,
		backoff: backoff.NewSequence(1 * time.Second),
		room:    &bilibili.LiveRoomInfoDetail{RoomID: 42},
	}
	r.recording.Store(42, info)

	if !r.Stop(42) {
		t.Fatal("Stop should report the task was removed")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("hook called %d times, want 1", got)
	}
	if got := gotRoom.Load(); got != 42 {
		t.Fatalf("hook room = %d, want 42", got)
	}
}

func TestStopNotifiesAllHooks(t *testing.T) {
	r := newTestRecorderService(t)

	var first, second atomic.Int32
	r.RegisterStopHook(func(int) { first.Add(1) })
	r.RegisterStopHook(func(int) { second.Add(1) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.recording.Store(43, &Info{
		ctx:     ctx,
		cancel:  cancel,
		backoff: backoff.NewSequence(1 * time.Second),
		room:    &bilibili.LiveRoomInfoDetail{RoomID: 43},
	})

	r.Stop(43)

	if first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("hooks called (%d, %d) times, want (1, 1)", first.Load(), second.Load())
	}
}

func TestRegisterStopHookIgnoresNil(t *testing.T) {
	r := newTestRecorderService(t)

	r.RegisterStopHook(nil)

	if len(r.stopHooks) != 0 {
		t.Fatalf("nil hook was registered, got %d hooks", len(r.stopHooks))
	}
}

func TestStopWithoutTaskDoesNotNotifyHooks(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	r.RegisterStopHook(func(int) { calls.Add(1) })

	if r.Stop(99) {
		t.Fatal("Stop should report no task was found")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("hook called %d times, want 0", got)
	}
}

// A graceful process shutdown cancels the service context without calling Stop,
// so hooks must stay silent and let the next startup resume recording.
func TestServiceShutdownDoesNotNotifyHooks(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	r.RegisterStopHook(func(int) { calls.Add(1) })

	ctx, cancel := context.WithCancel(context.Background())
	info := &Info{
		ctx:     ctx,
		cancel:  cancel,
		backoff: backoff.NewSequence(1 * time.Second),
		room:    &bilibili.LiveRoomInfoDetail{RoomID: 7},
	}
	r.recording.Store(7, info)

	// Mirrors the fx.StopHook: cancel the service context, do not call Stop.
	cancel()
	r.wg.Wait()

	if got := calls.Load(); got != 0 {
		t.Fatalf("hook called %d times on shutdown, want 0", got)
	}
	if r.GetStatus(7) != Idle {
		t.Fatalf("expected idle status after context cancel, got %v", r.GetStatus(7))
	}
}

// Hooks run while the task is still registered, so a concurrent status poll
// never observes "idle without a stop reason".
func TestStopHookSeesTaskStillRegistered(t *testing.T) {
	r := newTestRecorderService(t)

	var statusAtHook atomic.Value
	r.RegisterStopHook(func(roomID int) {
		statusAtHook.Store(string(r.GetStatus(roomID)))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	info := &Info{
		ctx:     ctx,
		cancel:  cancel,
		backoff: backoff.NewSequence(1 * time.Second),
		room:    &bilibili.LiveRoomInfoDetail{RoomID: 44},
	}
	info.status.Store(recordingPtr)
	r.recording.Store(44, info)

	r.Stop(44)

	got, _ := statusAtHook.Load().(string)
	if got != string(Recording) {
		t.Fatalf("hook observed status %q, want %q: task must still be registered", got, Recording)
	}
}
