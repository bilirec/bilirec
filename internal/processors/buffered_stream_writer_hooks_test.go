package processors_test

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/processors"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/bilirec/bilirec/pkg/pool"
)

func TestBufferedStreamWriter_BytesWrittenOnWriteOnly(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "out.bin")

	var written int
	writerInfo := processors.NewBufferedStreamWriter(
		testFile,
		processors.WithBufferSize(64*1024),
		processors.WithChanBufferSize(1),
		processors.WithBytesPool(pool.NewBucketedBytesPool(16*1024)),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithOnBytesWritten(func(n int) { written += n }),
	)
	pipe := pipeline.New(writerInfo)

	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}

	chunk := make([]byte, 1024)
	if _, err := pipe.Process(ctx, chunk); err != nil {
		t.Fatalf("process: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for written == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if written != len(chunk) {
		t.Fatalf("expected %d bytes written callback, got %d", len(chunk), written)
	}

	pipe.Close()
}

func TestBufferedStreamWriter_EnqueueWaitHook(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "out.bin")

	var waits atomic.Int64
	writerInfo := processors.NewBufferedStreamWriter(
		testFile,
		// A 64KB buffer forces every 1MB chunk straight to the file, so the
		// writer goroutine cannot drain the queue as fast as the producer fills it.
		processors.WithBufferSize(64*1024),
		processors.WithChanBufferSize(1),
		processors.WithBytesPool(pool.NewBucketedBytesPool(16*1024)),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithOnEnqueueWait(func(ev processors.EnqueueWaitEvent) {
			waits.Add(1)
			if ev.Bytes <= 0 {
				t.Errorf("unexpected enqueue wait event: %+v", ev)
			}
		}),
	)
	pipe := pipeline.New(writerInfo)

	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}

	// A full queue of 1MB chunks reaches the reporting threshold. Keep feeding
	// until the writer falls behind once; the probe only reports real blocking.
	chunk := make([]byte, 1<<20)
	deadline := time.Now().Add(5 * time.Second)
	for waits.Load() == 0 && time.Now().Before(deadline) {
		if _, err := pipe.Process(ctx, chunk); err != nil {
			t.Fatalf("process: %v", err)
		}
	}
	if waits.Load() == 0 {
		t.Fatal("expected enqueue wait callback when writer queue backs up")
	}

	pipe.Close()
}

// A full queue of tiny chunks is shallow backpressure (a few hundred KB at
// low bitrates), so it must not report enqueue wait and trigger the
// "write slower than bitrate" alert at recording start.
func TestBufferedStreamWriter_ShallowBacklogNoEnqueueWait(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "out.bin")

	var waits int
	writerInfo := processors.NewBufferedStreamWriter(
		testFile,
		processors.WithBufferSize(64*1024),
		processors.WithChanBufferSize(1),
		processors.WithBytesPool(pool.NewBucketedBytesPool(16*1024)),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithOnEnqueueWait(func(ev processors.EnqueueWaitEvent) {
			waits++
		}),
	)
	pipe := pipeline.New(writerInfo)

	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}

	chunk := make([]byte, 512)
	for i := 0; i < 8; i++ {
		if _, err := pipe.Process(ctx, chunk); err != nil {
			t.Fatalf("process %d: %v", i, err)
		}
	}

	time.Sleep(100 * time.Millisecond)
	if waits != 0 {
		t.Fatalf("shallow backlog must not report enqueue wait, got %d", waits)
	}

	pipe.Close()
}

// A send that finds room in the queue is not backpressure, so it must not
// report enqueue wait even though the hook is installed.
func TestBufferedStreamWriter_NoEnqueueWaitWithoutBacklog(t *testing.T) {
	tempDir := t.TempDir()
	testFile := filepath.Join(tempDir, "out.bin")

	var waits int
	writerInfo := processors.NewBufferedStreamWriter(
		testFile,
		processors.WithBufferSize(64*1024),
		processors.WithChanBufferSize(64),
		processors.WithBytesPool(pool.NewBucketedBytesPool(16*1024)),
		processors.WithSkipSmallFlushThreshold(0),
		processors.WithOnEnqueueWait(func(ev processors.EnqueueWaitEvent) {
			waits++
		}),
	)
	pipe := pipeline.New(writerInfo)

	ctx := context.Background()
	if err := pipe.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}

	chunk := make([]byte, 256)
	if _, err := pipe.Process(ctx, chunk); err != nil {
		t.Fatalf("process: %v", err)
	}

	if waits != 0 {
		t.Fatalf("expected no enqueue wait while the queue has room, got %d", waits)
	}

	pipe.Close()
}
