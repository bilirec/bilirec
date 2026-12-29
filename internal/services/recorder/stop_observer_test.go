package recorder

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/pkg/backoff"
)

func TestStopNotifiesObserver(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	var gotRoom atomic.Int32
	r.SetStopObserver(func(roomID int) {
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
		t.Fatalf("observer called %d times, want 1", got)
	}
	if got := gotRoom.Load(); got != 42 {
		t.Fatalf("observer room = %d, want 42", got)
	}
}

func TestStopWithoutTaskDoesNotNotifyObserver(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	r.SetStopObserver(func(int) { calls.Add(1) })

	if r.Stop(99) {
		t.Fatal("Stop should report no task was found")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("observer called %d times, want 0", got)
	}
}

// A graceful process shutdown cancels the service context without calling Stop,
// so the observer must stay silent and let the next startup resume recording.
func TestServiceShutdownDoesNotNotifyObserver(t *testing.T) {
	r := newTestRecorderService(t)

	var calls atomic.Int32
	r.SetStopObserver(func(int) { calls.Add(1) })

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
		t.Fatalf("observer called %d times on shutdown, want 0", got)
	}
	if r.GetStatus(7) != Idle {
		t.Fatalf("expected idle status after context cancel, got %v", r.GetStatus(7))
	}
}
