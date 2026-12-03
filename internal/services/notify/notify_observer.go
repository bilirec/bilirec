package notify

import (
	"time"

	"github.com/bilirec/bilirec/internal/modules/metrics"
	"github.com/bilirec/bilirec/pkg/rw"
)

// streamNotifyObserver forwards threshold crossings to metrics alerts.
// Byte callbacks return immediately. Alert updates take the metricsAlerts mutex
// only for an O(1) bucket change; publishPayload sends the push on its own
// goroutines. See metrics.StreamObserver.
type streamNotifyObserver struct {
	svc *Service
}

func (o *streamNotifyObserver) OnBytesRead(_ int, _ metrics.StreamObservationMeta, _ int) {}

func (o *streamNotifyObserver) OnBytesWritten(_ int, _ metrics.StreamObservationMeta, _ int) {}

func (o *streamNotifyObserver) OnTimelineGap(roomID int, meta metrics.StreamObservationMeta, delta time.Duration) {
	o.svc.observeRecordingTimelineGap(recordingAlertContextFromMeta(roomID, meta), delta)
}

func (o *streamNotifyObserver) OnFlush(roomID int, meta metrics.StreamObservationMeta, duration time.Duration, kind rw.FlushSyncKind) {
	if kind == rw.FlushKindClose || duration <= metrics.SlowFlushMetricThreshold {
		return
	}
	o.svc.observeRecordingSlowFlush(recordingAlertContextFromMeta(roomID, meta))
}

func (o *streamNotifyObserver) OnSync(roomID int, meta metrics.StreamObservationMeta, duration time.Duration, kind rw.FlushSyncKind) {
	if kind == rw.FlushKindClose || duration <= metrics.SlowSyncMetricThreshold {
		return
	}
	o.svc.observeRecordingSlowSync(recordingAlertContextFromMeta(roomID, meta))
}

func (o *streamNotifyObserver) OnEnqueueWait(roomID int, meta metrics.StreamObservationMeta, wait time.Duration) {
	o.svc.observeRecordingEnqueueWait(recordingAlertContextFromMeta(roomID, meta), wait)
}

// --- private helpers ---

func recordingAlertContextFromMeta(roomID int, meta metrics.StreamObservationMeta) recordingAlertContext {
	return recordingAlertContext{
		roomID:    roomID,
		streamer:  meta.Streamer,
		roomTitle: meta.RoomTitle,
	}
}
