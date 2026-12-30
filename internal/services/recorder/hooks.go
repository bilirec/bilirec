package recorder

import (
	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/internal/processors"
	rs "github.com/bilirec/bilirec/internal/record_strategies"
)

// StopHook observes a recording task being torn down by Stop.
type StopHook func(roomID int)

// RegisterStopHook registers a callback fired when Stop tears down a recording
// task. Call only during application wiring; the callback must return quickly
// and must not block on I/O.
func (r *Service) RegisterStopHook(fn StopHook) {
	if fn == nil {
		return
	}
	r.stopHooksMu.Lock()
	r.stopHooks = append(r.stopHooks, fn)
	r.stopHooksMu.Unlock()
}

// --- private ---

func (r *Service) pipelineHooks(sess *metrics.StreamObservation) rs.PipelineHooks {
	return rs.PipelineHooks{
		OnBytesWritten: sess.AddBytesWritten,
		OnFlush: func(ev processors.FlushEvent) {
			sess.RecordFlush(ev.Duration, ev.Kind)
		},
		OnSync: func(ev processors.SyncEvent) {
			sess.RecordSync(ev.Duration, ev.Kind)
		},
		OnEnqueueWait: func(ev processors.EnqueueWaitEvent) {
			sess.RecordEnqueueWait(ev.Duration)
		},
		OnTimelineGap: func(g processors.TimelineGap) {
			sess.RecordTimelineGap(g.Delta)
		},
	}
}

func (r *Service) notifyStopHooks(roomID int) {
	r.stopHooksMu.RLock()
	hooks := r.stopHooks
	r.stopHooksMu.RUnlock()
	for _, fn := range hooks {
		fn(roomID)
	}
}
