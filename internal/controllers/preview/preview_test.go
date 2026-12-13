package preview

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	pvs "github.com/bilirec/bilirec/internal/services/preview"
	"github.com/bilirec/bilirec/pkg/flv"
	"github.com/bilirec/bilirec/pkg/pipeline"
	"github.com/gofiber/fiber/v3"
	"go.uber.org/fx"
)

func withPreviewTestConfig(t *testing.T) {
	bootConfigReadOnly(t)
}

func TestMediaStreamsFanout(t *testing.T) {
	withPreviewTestConfig(t)

	svc := pvs.NewService(nil)
	pipe := pipeline.New(svc.Tap(1, "a.ts", ".ts", false))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}

	chunk := bytes.Repeat([]byte{0x47}, 188)
	app := fiber.New()
	NewController(app, svc)

	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = pipe.Process(context.Background(), chunk)
		pipe.Close()
	}()

	req := httptest.NewRequest(http.MethodGet, "/preview/rooms/1/media", nil)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get(fiber.HeaderContentType); ct != "video/mp2t" {
		t.Fatalf("content-type=%s", ct)
	}
	if cc := resp.Header.Get(fiber.HeaderCacheControl); cc != "no-store, no-cache, must-revalidate" {
		t.Fatalf("cache-control=%s", cc)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal("expected X-Accel-Buffering: no")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(body, chunk) {
		t.Fatalf("len=%d", len(body))
	}
}

func TestMediaRequiresRecording(t *testing.T) {
	withPreviewTestConfig(t)
	app := fiber.New()
	NewController(app, pvs.NewService(nil))
	req := httptest.NewRequest(http.MethodGet, "/preview/rooms/1/media", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d", resp.StatusCode)
	}
}

func TestFLVBootstrapUsedInHTTP(t *testing.T) {
	withPreviewTestConfig(t)
	svc := pvs.NewService(nil)
	pipe := pipeline.New(svc.Tap(2, "a.flv", ".flv", false))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}

	seq := flv.NewTagBytes(flv.TagTypeVideo, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01})
	key := flv.NewTagBytes(flv.TagTypeVideo, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 'K'})
	flv.SetTagTimestamp(key, 5_000)
	var head bytes.Buffer
	head.Write(flv.NewFileHeaderBytes())
	head.Write(seq)
	if _, err := pipe.Process(context.Background(), head.Bytes()); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	NewController(app, svc)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = pipe.Process(context.Background(), key)
		pipe.Close()
	}()

	req := httptest.NewRequest(http.MethodGet, "/preview/rooms/2/media", nil)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(body, flv.NewFileHeaderBytes()) {
		t.Fatal("missing header")
	}
	if !bytes.Contains(body, []byte{'K'}) {
		t.Fatal("missing keyframe")
	}
}

func TestFLVAudioOnlyBootstrapUsedInHTTP(t *testing.T) {
	withPreviewTestConfig(t)

	svc := pvs.NewService(nil)
	pipe := pipeline.New(svc.Tap(3, "a.flv", ".flv", true))
	if err := pipe.Open(context.Background()); err != nil {
		t.Fatal(err)
	}

	aSeq := flv.NewTagBytes(flv.TagTypeAudio, []byte{0xaf, 0x00, 0x12, 0x10})
	aRaw := flv.NewTagBytes(flv.TagTypeAudio, []byte{0xaf, 0x01, 0x44})
	var head bytes.Buffer
	head.Write(flv.NewFileHeaderBytes())
	head.Write(aSeq)
	if _, err := pipe.Process(context.Background(), head.Bytes()); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	NewController(app, svc)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = pipe.Process(context.Background(), aRaw)
		pipe.Close()
	}()

	req := httptest.NewRequest(http.MethodGet, "/preview/rooms/3/media", nil)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	audioHdr := flv.NewFileHeaderBytesWithFlags(flv.TypeFlagAudio)
	if !bytes.HasPrefix(body, audioHdr) {
		t.Fatal("missing audio-only header")
	}
	if !bytes.Contains(body, []byte{0x44}) {
		t.Fatal("missing AAC raw")
	}
}

func bootConfigReadOnly(tb testing.TB) {
	tb.Helper()
	old := config.ReadOnly
	app := fx.New(config.Module, fx.NopLogger, fx.Invoke(func(*config.Config) {}))
	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = app.Stop(ctx)
		config.ReadOnly = old
	})
}
