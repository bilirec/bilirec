package notify

import (
	"fmt"
	"math"
	"time"
)

const (
	metricsEventTimelineGap = "metrics_timeline_gap"
	metricsEventSlowIO      = "metrics_slow_io"
	metricsEventEnqueueWait = "metrics_enqueue_wait"
)

// ClearRecordingMetricsAlerts drops in-memory alert state when a recording session ends.
func (s *Service) ClearRecordingMetricsAlerts(roomID int) {
	s.metricsAlerts.clearRoom(roomID)
}

// --- private: types, methods, then package helpers ---

// recordingAlertContext identifies a room for metrics alert aggregation and push payloads.
type recordingAlertContext struct {
	roomID    int
	streamer  string
	roomTitle string
}

// observeRecordingTimelineGap accumulates collapsed media time and notifies each time another 30s is crossed.
func (s *Service) observeRecordingTimelineGap(ctx recordingAlertContext, delta time.Duration) {
	if delta <= 0 || ctx.roomID <= 0 {
		return
	}
	s.metricsAlerts.observe(ctx, metricsAlertTimeline, delta.Seconds())
}

// observeRecordingSlowFlush counts slow flush events toward the shared slow-I/O
// total. The third combined flush/sync crossing fires, then every further third crossing.
func (s *Service) observeRecordingSlowFlush(ctx recordingAlertContext) {
	if ctx.roomID <= 0 {
		return
	}
	s.metricsAlerts.observe(ctx, metricsAlertSlowIO, 1)
}

// observeRecordingSlowSync counts slow fsync events toward the same slow-I/O total as flushes.
func (s *Service) observeRecordingSlowSync(ctx recordingAlertContext) {
	if ctx.roomID <= 0 {
		return
	}
	s.metricsAlerts.observe(ctx, metricsAlertSlowIO, 1)
}

// observeRecordingEnqueueWait accumulates queue wait and notifies each time another 2s is crossed.
func (s *Service) observeRecordingEnqueueWait(ctx recordingAlertContext, wait time.Duration) {
	if wait <= 0 || ctx.roomID <= 0 {
		return
	}
	s.metricsAlerts.observe(ctx, metricsAlertEnqueue, wait.Seconds())
}

func (s *Service) fireMetricsAlert(roomID int, kind metricsAlertKind, sum float64, streamer, roomTitle string) {
	eventType, message, alertValue := metricsAlertEventPayload(kind, sum)
	if eventType == "" {
		return
	}

	log.Infof("指标告警 room=%d：%s（本场累计 %.2f）", roomID, message, sum)

	s.publishJSON(Event{
		Type:       eventType,
		RoomID:     roomID,
		Streamer:   streamer,
		RoomTitle:  roomTitle,
		Message:    message,
		Timestamp:  time.Now().Unix(),
		AlertValue: alertValue,
	})
}

func metricsAlertEventPayload(kind metricsAlertKind, sum float64) (eventType, message string, alertValue float64) {
	switch kind {
	case metricsAlertEnqueue:
		return metricsEventEnqueueWait,
			fmt.Sprintf("由于写入速度低于直播码率的缘故，本次录制的数据写入已累计等待 %.1f 秒，录播可能出现卡顿或分段延迟。", sum),
			sum
	case metricsAlertSlowIO:
		count := int(math.Round(sum))
		return metricsEventSlowIO,
			fmt.Sprintf("由于存储设备响应过慢的缘故，本次录制的数据写入曾受阻 %d 次，录播可能出现卡顿，严重时会影响分段完整性。", count),
			sum
	case metricsAlertTimeline:
		return metricsEventTimelineGap,
			fmt.Sprintf("由于网络不稳定的缘故，从上游源接收到的直播流不连续，导致本次录制内容已缺失 %s，录播极大概率已出现跳帧现象。", formatTimelineGapAmount(sum)),
			sum
	default:
		return "", "", 0
	}
}

func formatTimelineGapAmount(seconds float64) string {
	if seconds < 90 {
		return fmt.Sprintf("%.0f 秒", math.Round(seconds))
	}
	minutes := seconds / 60
	if minutes < 10 {
		return fmt.Sprintf("%.1f 分钟", minutes)
	}
	return fmt.Sprintf("%.0f 分钟", math.Round(minutes))
}
