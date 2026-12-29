package hls

import (
	"slices"
	"time"
)

const defaultSegmentDuration = 2 * time.Second

// PlaylistSequenceGapDuration estimates missing media time from a playlist sequence hole.
//
// It prefers the median EXTINF of the current window because EXT-X-TARGETDURATION
// is an upper bound that CDNs commonly round up (Bilibili advertises target=2.0s
// while EXTINF stays at 1.0s). Falling back to the target duration only when no
// segment duration is known keeps the estimate from overshooting by the same factor.
func PlaylistSequenceGapDuration(pl *Playlist, lost int64) time.Duration {
	if lost <= 0 || pl == nil {
		return 0
	}
	segDur := medianSegmentDuration(pl.Segments)
	if segDur <= 0 {
		segDur = pl.TargetDuration
	}
	if segDur <= 0 {
		return time.Duration(lost) * defaultSegmentDuration
	}
	return time.Duration(float64(lost) * segDur * float64(time.Second))
}

// medianSegmentDuration returns the median EXTINF of segs, ignoring non-positive
// entries. Zero means no usable duration was found.
func medianSegmentDuration(segs []Segment) float64 {
	if len(segs) == 0 {
		return 0
	}
	durations := make([]float64, 0, len(segs))
	for _, seg := range segs {
		if seg.Duration > 0 {
			durations = append(durations, seg.Duration)
		}
	}
	if len(durations) == 0 {
		return 0
	}
	slices.Sort(durations)
	return durations[len(durations)/2]
}
