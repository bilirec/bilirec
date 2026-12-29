package record_strategies

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/processors"
	"github.com/bilirec/bilirec/pkg/pipeline"
)

func testInitSegment(brand string) []byte {
	init := make([]byte, 20)
	init[0] = 0x00
	init[1] = 0x00
	init[2] = 0x00
	init[3] = 0x14
	copy(init[4:8], "ftyp")
	copy(init[8:12], []byte(brand))
	copy(init[16:20], []byte(brand))
	return init
}

func testMediaFragment() []byte {
	return testMediaFragmentSeq(0)
}

func testMediaFragmentSeq(seq byte) []byte {
	moof := make([]byte, 16)
	moof[0] = 0x00
	moof[1] = 0x00
	moof[2] = 0x00
	moof[3] = 0x10
	copy(moof[4:8], "moof")
	copy(moof[8:12], "mfhd")
	moof[12] = 0x00
	moof[13] = 0x00
	moof[14] = 0x00
	moof[15] = seq
	return moof
}

func ensureSegmentCommitted(ctx context.Context, pipe *pipeline.Pipe[[]byte]) {
	const minBytes = 1024
	for seq := 0; seq*16 < minBytes+16; seq++ {
		if _, err := pipe.Process(ctx, testMediaFragmentSeq(byte(seq%256))); err != nil {
			panic(err)
		}
	}
}

func fileStartsWithFtyp(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if len(data) < 8 {
		return false, nil
	}
	return string(data[4:8]) == "ftyp", nil
}

func TestHlsFmp4Strategy_SkipsDuplicateInitInSingleFile(t *testing.T) {
	ensureBenchmarkConfig()
	ctx := context.Background()
	strategy := NewHlsFmp4Strategy(10000)
	outPath := filepath.Join(t.TempDir(), "single.fmp4")

	pipe, err := strategy.BuildPipeline(ctx, outPath, &RotationState{Data: map[string][]byte{}}, PipelineHooks{})
	if err != nil {
		t.Fatalf("BuildPipeline: %v", err)
	}
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}

	init := testInitSegment("isom")
	for _, chunk := range [][]byte{init, testMediaFragment(), init, testMediaFragment()} {
		if _, err := pipe.Process(ctx, chunk); err != nil {
			t.Fatalf("Process: %v", err)
		}
	}
	ensureSegmentCommitted(ctx, pipe)
	pipe.Close()

	ok, err := fileStartsWithFtyp(outPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !ok {
		t.Fatal("expected output file to start with ftyp")
	}

	st, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	wantMin := int64(len(init) + len(testMediaFragment())*2)
	if st.Size() < wantMin {
		t.Fatalf("expected file size >= %d, got %d", wantMin, st.Size())
	}
}

func TestHlsFmp4Strategy_RotatesOnChangedInitWithPendingReplay(t *testing.T) {
	ensureBenchmarkConfig()
	ctx := context.Background()
	strategy := NewHlsFmp4Strategy(10000)
	dir := t.TempDir()
	seg0 := filepath.Join(dir, "seg0.fmp4")
	seg1 := filepath.Join(dir, "seg1.fmp4")

	pipe0, err := strategy.BuildPipeline(ctx, seg0, &RotationState{Data: map[string][]byte{}}, PipelineHooks{})
	if err != nil {
		t.Fatalf("BuildPipeline seg0: %v", err)
	}
	if err := pipe0.Open(ctx); err != nil {
		t.Fatalf("Open seg0: %v", err)
	}

	init1 := testInitSegment("isom")
	moof1 := testMediaFragment()
	if _, err := pipe0.Process(ctx, init1); err != nil {
		t.Fatalf("Process init1: %v", err)
	}
	if _, err := pipe0.Process(ctx, moof1); err != nil {
		t.Fatalf("Process moof1: %v", err)
	}

	init2 := testInitSegment("mp42")
	_, procErr := pipe0.Process(ctx, init2)
	if !errors.Is(procErr, processors.ErrFmp4Discontinuity) {
		t.Fatalf("expected discontinuity, got %v", procErr)
	}
	ensureSegmentCommitted(ctx, pipe0)
	pipe0.Close()

	handle := strategy.HandleErr(procErr)
	if handle.Action != ErrActionRotate {
		t.Fatalf("expected rotate action, got %v", handle.Action)
	}
	if len(handle.State.Data[fmp4StatePendingInit]) == 0 {
		t.Fatal("expected pending init in rotation state")
	}

	pipe1, err := strategy.BuildPipeline(ctx, seg1, handle.State, PipelineHooks{})
	if err != nil {
		t.Fatalf("BuildPipeline seg1: %v", err)
	}
	if err := pipe1.Open(ctx); err != nil {
		t.Fatalf("Open seg1: %v", err)
	}

	moof2 := testMediaFragment()
	if _, err := pipe1.Process(ctx, moof2); err != nil {
		t.Fatalf("Process moof2: %v", err)
	}
	ensureSegmentCommitted(ctx, pipe1)
	pipe1.Close()

	ok0, err := fileStartsWithFtyp(seg0)
	if err != nil {
		t.Fatalf("Read seg0: %v", err)
	}
	if !ok0 {
		t.Fatal("seg0 should start with ftyp")
	}

	ok1, err := fileStartsWithFtyp(seg1)
	if err != nil {
		t.Fatalf("Read seg1: %v", err)
	}
	if !ok1 {
		t.Fatal("seg1 should start with ftyp after init writer replay")
	}

	data1, err := os.ReadFile(seg1)
	if err != nil {
		t.Fatalf("Read seg1 bytes: %v", err)
	}
	if len(data1) < len(init2)+len(moof2) {
		t.Fatalf("seg1 too small: %d", len(data1))
	}
	off := len(init2)
	if string(data1[off+4:off+8]) != "moof" {
		t.Fatalf("expected moof after init in seg1, got %q", string(data1[off+4:off+8]))
	}
}

func testIsoBox(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

// testTrackedInit builds ftyp+moov with one video trak so the normalizer can
// learn the track's timescale. A different timescale also changes the init
// identity, which is what makes the box guard request a rotation.
func testTrackedInit(trackID, timescale uint32) []byte {
	ftyp := testIsoBox("ftyp", append([]byte("isom\x00\x00\x00\x00"), []byte("isom")...))

	tkhd := make([]byte, 92)
	binary.BigEndian.PutUint32(tkhd[0:4], uint32(len(tkhd)))
	copy(tkhd[4:8], "tkhd")
	binary.BigEndian.PutUint32(tkhd[20:24], trackID)

	mdhd := make([]byte, 32)
	binary.BigEndian.PutUint32(mdhd[0:4], uint32(len(mdhd)))
	copy(mdhd[4:8], "mdhd")
	binary.BigEndian.PutUint32(mdhd[20:24], timescale)

	trak := testIsoBox("trak", append(append([]byte{}, tkhd...), testIsoBox("mdia", mdhd)...))
	return append(ftyp, testIsoBox("moov", trak)...)
}

func testTrackedFragment(trackID, decodeTime uint32) []byte {
	tfhd := make([]byte, 16)
	binary.BigEndian.PutUint32(tfhd[0:4], uint32(len(tfhd)))
	copy(tfhd[4:8], "tfhd")
	binary.BigEndian.PutUint32(tfhd[12:16], trackID)

	tfdt := make([]byte, 16)
	binary.BigEndian.PutUint32(tfdt[0:4], uint32(len(tfdt)))
	copy(tfdt[4:8], "tfdt")
	binary.BigEndian.PutUint32(tfdt[12:16], decodeTime)

	return testIsoBox("moof", testIsoBox("traf", append(tfhd, tfdt...)))
}

// After a rotation the new file only sees media: the box guard consumed the init
// that triggered the rotation. Gap detection must still work in that file.
func TestHlsFmp4Strategy_RotatedFileStillReportsTimelineGap(t *testing.T) {
	ensureBenchmarkConfig()
	ctx := context.Background()
	strategy := NewHlsFmp4Strategy(10000)
	dir := t.TempDir()
	seg0 := filepath.Join(dir, "seg0.fmp4")
	seg1 := filepath.Join(dir, "seg1.fmp4")

	pipe0, err := strategy.BuildPipeline(ctx, seg0, &RotationState{Data: map[string][]byte{}}, PipelineHooks{})
	if err != nil {
		t.Fatalf("BuildPipeline seg0: %v", err)
	}
	if err := pipe0.Open(ctx); err != nil {
		t.Fatalf("Open seg0: %v", err)
	}

	init1 := testTrackedInit(1, 1000)
	if _, err := pipe0.Process(ctx, init1); err != nil {
		t.Fatalf("Process init1: %v", err)
	}
	if _, err := pipe0.Process(ctx, testTrackedFragment(1, 0)); err != nil {
		t.Fatalf("Process fragment1: %v", err)
	}
	ensureSegmentCommitted(ctx, pipe0)

	init2 := testTrackedInit(1, 90000)
	_, procErr := pipe0.Process(ctx, init2)
	if !errors.Is(procErr, processors.ErrFmp4Discontinuity) {
		t.Fatalf("expected discontinuity, got %v", procErr)
	}
	pipe0.Close()

	handle := strategy.HandleErr(procErr)
	if handle.Action != ErrActionRotate {
		t.Fatalf("expected rotate action, got %v", handle.Action)
	}

	var gaps []time.Duration
	hooks := PipelineHooks{OnTimelineGap: func(g processors.TimelineGap) {
		gaps = append(gaps, g.Delta)
	}}
	pipe1, err := strategy.BuildPipeline(ctx, seg1, handle.State, hooks)
	if err != nil {
		t.Fatalf("BuildPipeline seg1: %v", err)
	}
	if err := pipe1.Open(ctx); err != nil {
		t.Fatalf("Open seg1: %v", err)
	}

	// First fragment of the new file is the reference, not a gap.
	if _, err := pipe1.Process(ctx, testTrackedFragment(1, 0)); err != nil {
		t.Fatalf("Process fragment2: %v", err)
	}
	if len(gaps) != 0 {
		t.Fatalf("first fragment of rotated file must not report a gap, got %v", gaps)
	}

	// 12s of media time at timescale 90000, above the 10s unlearned threshold.
	if _, err := pipe1.Process(ctx, testTrackedFragment(1, 12*90000)); err != nil {
		t.Fatalf("Process fragment3: %v", err)
	}
	if len(gaps) == 0 {
		t.Fatal("rotated file lost timeline gap detection: no gap reported")
	}
	ensureSegmentCommitted(ctx, pipe1)
	pipe1.Close()

	ok1, err := fileStartsWithFtyp(seg1)
	if err != nil {
		t.Fatalf("Read seg1: %v", err)
	}
	if !ok1 {
		t.Fatal("seg1 should still start with ftyp after init replay")
	}
}
