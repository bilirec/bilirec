package hls

import (
	"encoding/binary"
	"slices"
	"time"
)

const (
	boxTypeMoov = 0x6d6f6f76 // "moov"
	boxTypeTrak = 0x7472616b // "trak"
	boxTypeMdia = 0x6d646961 // "mdia"
	boxTypeMdhd = 0x6d646864 // "mdhd"
)

const (
	// fmp4TimelineForwardThreshold is the absolute forward jump reported before
	// a track's segment cadence is known.
	fmp4TimelineForwardThreshold = 10 * time.Second
	// fmp4TimelineMinLostMedia is the smallest lost-media amount reported once
	// cadence is known. Smaller forward deltas are ordinary segment jitter.
	fmp4TimelineMinLostMedia = 2 * time.Second
	// fmp4TimelineStepSamples is how many recent steps the cadence median uses.
	fmp4TimelineStepSamples = 8
)

// SegmentHasMoov reports whether data contains a top-level moov box (init segment).
func SegmentHasMoov(data []byte) bool {
	for off := 0; off < len(data); {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		if typ == boxTypeMoov {
			return true
		}
		off += size
	}
	return false
}

// TrackTimescalesFromInit maps each trak track_ID to that trak's mdhd timescale.
// A missing or truncated trak is omitted. The result is nil when no trak yields both fields.
func TrackTimescalesFromInit(init []byte) map[uint32]uint32 {
	if !SegmentHasMoov(init) {
		return nil
	}
	out := make(map[uint32]uint32)
	for off := 0; off < len(init); {
		size, typ, _, ok := readBoxHeaderCode(init, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeMoov {
			collectTrackTimescales(init, off+8, boxEnd, out)
		}
		off = boxEnd
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FragmentTimeline tracks per-track tfdt decode times and the recent segment
// cadence of one fMP4 stream.
//
// The previous fragment's first tfdt is still present in the file, so a forward
// delta of one segment is normal. Note reports only the media that is missing
// beyond that, using the median of recent steps as the expected advance.
type FragmentTimeline struct {
	tracks map[uint32]*trackTimeline
}

// NewFragmentTimeline returns an empty tracker.
func NewFragmentTimeline() *FragmentTimeline {
	return &FragmentTimeline{tracks: make(map[uint32]*trackTimeline)}
}

// Note consumes one fragment and returns the largest lost media duration.
// timescales is track_ID → mdhd timescale. A track missing from the map is skipped.
func (t *FragmentTimeline) Note(data []byte, timescales map[uint32]uint32) time.Duration {
	if len(timescales) == 0 || len(data) == 0 {
		return 0
	}

	var maxGap time.Duration
	for off := 0; off < len(data); {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeMoof {
			if gap := t.noteMoof(data, off+8, boxEnd, timescales); gap > maxGap {
				maxGap = gap
			}
		}
		off = boxEnd
	}
	return maxGap
}

// --- private: methods, then package helpers ---

func (t *FragmentTimeline) track(trackID uint32) *trackTimeline {
	if t.tracks == nil {
		t.tracks = make(map[uint32]*trackTimeline)
	}
	tl, ok := t.tracks[trackID]
	if !ok {
		tl = &trackTimeline{}
		t.tracks[trackID] = tl
	}
	return tl
}

func (t *FragmentTimeline) noteMoof(data []byte, start, end int, timescales map[uint32]uint32) time.Duration {
	var maxGap time.Duration
	for off := start; off < end; {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeTraf {
			if gap := t.noteTraf(data, off, boxEnd, timescales); gap > maxGap {
				maxGap = gap
			}
		}
		off = boxEnd
	}
	return maxGap
}

func (t *FragmentTimeline) noteTraf(data []byte, trafStart, trafEnd int, timescales map[uint32]uint32) time.Duration {
	trackID := uint32(0)
	for off := trafStart + 8; off < trafEnd; {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeTfhd {
			if id, found := TfhdTrackID(data, off, boxEnd); found {
				trackID = id
				break
			}
		}
		off = boxEnd
	}

	timescale := timescales[trackID]
	if trackID == 0 || timescale == 0 {
		return 0
	}

	for off := trafStart + 8; off < trafEnd; {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeTfdt {
			raw, okTfdt := rawTfdtValue(data, off, boxEnd)
			if !okTfdt {
				return 0
			}
			return t.track(trackID).note(raw, timescale)
		}
		off = boxEnd
	}
	return 0
}

func collectTrackTimescales(data []byte, start, end int, out map[uint32]uint32) {
	for off := start; off < end; {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeTrak {
			if id, ts, okTrak := trakIDAndTimescale(data, off+8, boxEnd); okTrak {
				out[id] = ts
			}
		}
		off = boxEnd
	}
}

func trakIDAndTimescale(data []byte, start, end int) (trackID, timescale uint32, ok bool) {
	var haveID, haveTS bool
	for off := start; off < end; {
		size, typ, _, okBox := readBoxHeaderCode(data, off)
		if !okBox {
			break
		}
		boxEnd := off + size
		switch typ {
		case boxTypeTkhd:
			id, _, _, okID := tkhdMuxFields(data, off, boxEnd)
			if okID {
				trackID = id
				haveID = true
			}
		case boxTypeMdia:
			if ts, okTS := mdhdTimescaleIn(data, off+8, boxEnd); okTS {
				timescale = ts
				haveTS = true
			}
		}
		off = boxEnd
	}
	if !haveID || !haveTS || timescale == 0 {
		return 0, 0, false
	}
	return trackID, timescale, true
}

func mdhdTimescaleIn(data []byte, start, end int) (uint32, bool) {
	for off := start; off < end; {
		size, typ, _, ok := readBoxHeaderCode(data, off)
		if !ok {
			break
		}
		boxEnd := off + size
		if typ == boxTypeMdhd {
			if ts, okTS := mdhdTimescale(data, off, boxEnd); okTS {
				return ts, true
			}
		}
		off = boxEnd
	}
	return 0, false
}

func mdhdTimescale(data []byte, start, end int) (uint32, bool) {
	if end-start < 20 {
		return 0, false
	}
	if data[start+8] == 1 {
		if end-start < 32 {
			return 0, false
		}
		return binary.BigEndian.Uint32(data[start+28 : start+32]), true
	}
	return binary.BigEndian.Uint32(data[start+20 : start+24]), true
}

func rawTfdtValue(data []byte, start, end int) (uint64, bool) {
	if end-start < 16 {
		return 0, false
	}
	version := data[start+8]
	if version == 1 {
		if end-start < 20 {
			return 0, false
		}
		return binary.BigEndian.Uint64(data[start+12 : start+20]), true
	}
	return uint64(binary.BigEndian.Uint32(data[start+12 : start+16])), true
}

// trackTimeline holds one track's last tfdt and recent step samples.
type trackTimeline struct {
	lastRaw uint64
	hasLast bool
	steps   [fmp4TimelineStepSamples]time.Duration
	nSteps  int
	nextIdx int
}

// note records one fragment's tfdt and returns the lost media it implies.
// A backward tfdt is a clock reset or rewind artifact that the normalizer
// realigns, so it is not collapsed media time and must not count as a gap.
func (tl *trackTimeline) note(raw uint64, timescale uint32) time.Duration {
	prev, seen := tl.lastRaw, tl.hasLast
	tl.lastRaw, tl.hasLast = raw, true
	if !seen || timescale == 0 || raw <= prev {
		return 0
	}

	fwd := time.Duration(float64(raw-prev) * float64(time.Second) / float64(timescale))

	expected, learned := tl.medianStep()
	if !learned {
		if fwd > fmp4TimelineForwardThreshold {
			return fwd
		}
		tl.addStep(fwd)
		return 0
	}
	if lost := fwd - expected; lost >= fmp4TimelineMinLostMedia {
		return lost
	}
	// Do not sample an advance that already looks like a jump: a single dropped
	// fragment must not redefine the cadence the next gap is measured against.
	if fwd <= 2*expected {
		tl.addStep(fwd)
	}
	return 0
}

func (tl *trackTimeline) addStep(d time.Duration) {
	if d <= 0 {
		return
	}
	tl.steps[tl.nextIdx] = d
	tl.nextIdx = (tl.nextIdx + 1) % fmp4TimelineStepSamples
	if tl.nSteps < fmp4TimelineStepSamples {
		tl.nSteps++
	}
}

// medianStep returns the recent cadence. It needs at least two samples so a
// single anomalous advance cannot define what "normal" looks like.
func (tl *trackTimeline) medianStep() (time.Duration, bool) {
	if tl.nSteps < 2 {
		return 0, false
	}
	var buf [fmp4TimelineStepSamples]time.Duration
	copy(buf[:], tl.steps[:tl.nSteps])
	used := buf[:tl.nSteps]
	slices.Sort(used)
	return used[len(used)/2], true
}
