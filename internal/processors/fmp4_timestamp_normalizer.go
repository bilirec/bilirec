package processors

import (
	"context"
	"time"

	"github.com/bilirec/bilirec/pkg/logger"

	"github.com/bilirec/bilirec/pkg/hls"
	"github.com/bilirec/bilirec/pkg/pipeline"
)

// TimelineGap is a positive media timeline discontinuity reported to observers.
type TimelineGap struct {
	Delta time.Duration
}

// Fmp4TimestampNormalizerProcessor normalizes tfdt timestamps in fragmented MP4
// segments in place so concatenated segments keep monotonic decode timelines.
type Fmp4TimestampNormalizerProcessor struct {
	bases                  *map[uint32]uint64
	timeline               *hls.FragmentTimeline
	timescales             map[uint32]uint32
	seedInit               []byte
	onGap                  func(TimelineGap)
	warnedNoTimescales     bool
	segmentCount           uint64
	normalizedSegmentCount uint64
	normalizedTfdtTotal    uint64
}

// NewFmp4TimestampNormalizer returns a processor that measures timeline gaps and
// rewrites tfdt decode times. seedInit is the init segment carried across a file
// rotation: the box guard consumes that init before it reaches this processor, so
// without the seed the new file could never learn its timescales.
func NewFmp4TimestampNormalizer(bases *map[uint32]uint64, onGap func(TimelineGap), seedInit []byte) *pipeline.ProcessorInfo[[]byte] {
	return pipeline.NewProcessorInfo(
		"fmp4-timestamp-normalizer",
		&Fmp4TimestampNormalizerProcessor{
			bases:    bases,
			onGap:    onGap,
			seedInit: append([]byte(nil), seedInit...),
		},
	)
}

func (p *Fmp4TimestampNormalizerProcessor) Open(_ context.Context, _ logger.Logger) error {
	p.segmentCount = 0
	p.normalizedSegmentCount = 0
	p.normalizedTfdtTotal = 0
	p.timeline = hls.NewFragmentTimeline()
	p.timescales = hls.TrackTimescalesFromInit(p.seedInit)
	p.warnedNoTimescales = false
	return nil
}

func (p *Fmp4TimestampNormalizerProcessor) Process(_ context.Context, log logger.Logger, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}

	p.segmentCount++
	segmentNo := p.segmentCount

	if log.Enabled(logger.DebugLevel) && len(data) >= 8 {
		boxType := string(data[4:8])
		if segmentNo <= 3 || boxType == "ftyp" || segmentNo%60 == 0 {
			log.Debugf("fmp4 segment: box=%s size=%d seg=%d", boxType, len(data), segmentNo)
		}
	}

	// TrackTimescalesFromInit is a cheap top-level box walk that returns nil for
	// media-only fragments, so the learned map survives without an extra guard.
	if ts := hls.TrackTimescalesFromInit(data); len(ts) > 0 {
		p.timescales = ts
	}

	if gap := p.noteTimeline(data); gap > 0 {
		log.Warnf("fmp4：检测到媒体时间轴跳变（delta=%v，seg=%d）", gap, segmentNo)
		if p.onGap != nil {
			p.onGap(TimelineGap{Delta: gap})
		}
	} else if len(p.timescales) == 0 && !p.warnedNoTimescales {
		p.warnedNoTimescales = true
		log.Warnf("fmp4：尚未从 init 分片学到 timescale，媒体时间轴跳变将无法检测（seg=%d）", segmentNo)
	}

	if normalized := hls.NormalizeFragmentTimestamps(data, *p.bases); normalized > 0 {
		p.normalizedSegmentCount++
		p.normalizedTfdtTotal += uint64(normalized)
		if segmentNo <= 3 || normalized >= 16 {
			log.Debugf("fmp4 segment: normalized tfdt boxes=%d seg=%d", normalized, segmentNo)
		} else if segmentNo%60 == 0 {
			avg := float64(p.normalizedTfdtTotal) / float64(p.normalizedSegmentCount)
			log.Debugf("fmp4 segment: normalized tfdt summary seg=%d normalized-segments=%d total-boxes=%d avg=%.2f", segmentNo, p.normalizedSegmentCount, p.normalizedTfdtTotal, avg)
		}
	} else if segmentNo%60 == 0 {
		log.Debugf("fmp4 segment: normalized tfdt summary seg=%d normalized-segments=%d total-boxes=%d", segmentNo, p.normalizedSegmentCount, p.normalizedTfdtTotal)
	}

	return data, nil
}

func (p *Fmp4TimestampNormalizerProcessor) Close() error { return nil }

// --- private: methods, then package helpers ---

func (p *Fmp4TimestampNormalizerProcessor) noteTimeline(data []byte) time.Duration {
	if p.timeline == nil {
		p.timeline = hls.NewFragmentTimeline()
	}
	return p.timeline.Note(data, p.timescales)
}
