package subcheck

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/bilirec/bilirec/internal/services/recorder"
	"github.com/bilirec/bilirec/internal/services/subscribe"
	"github.com/bilirec/bilirec/pkg/backoff"
)

const (
	// maxAutoStartAttempts counts the first try plus one retry per autoStartRetryDelays entry.
	maxAutoStartAttempts = 6
	autoStartRetryTick   = 500 * time.Millisecond
)

// autoStartRetryDelays is the wait before each fast retry after a failed auto-start.
var autoStartRetryDelays = []time.Duration{time.Second, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second}

type autoStartRetry struct {
	sessionKey string
	attempts   int
	dueAt      time.Time
	delays     *backoff.Sequence
}

// --- private ---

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
