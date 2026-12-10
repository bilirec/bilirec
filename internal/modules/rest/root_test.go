package rest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/gofiber/fiber/v3"
	"go.uber.org/fx/fxtest"
)

func newRootTestApp(t *testing.T) *fiber.App {
	t.Helper()
	return provider(fxtest.NewLifecycle(t), &config.Config{})
}

func doRootRequest(t *testing.T, app *fiber.App, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: read body: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

func TestRootFallback_HealthAlwaysOK(t *testing.T) {
	app := newRootTestApp(t)

	status, body := doRootRequest(t, app, "/")
	if status != http.StatusOK {
		t.Fatalf("GET /: got %d, want 200", status)
	}
	if body != "OK" {
		t.Fatalf("GET /: got body %q, want %q", body, "OK")
	}
}

func TestRootFallback_VersionStillWorks(t *testing.T) {
	app := newRootTestApp(t)

	status, _ := doRootRequest(t, app, "/version")
	if status != http.StatusOK {
		t.Fatalf("GET /version: got %d, want 200", status)
	}
}

func TestRootFallback_UnknownPathStill404(t *testing.T) {
	app := newRootTestApp(t)

	status, _ := doRootRequest(t, app, "/not-a-route")
	if status != http.StatusNotFound {
		t.Fatalf("GET /not-a-route: got %d, want 404", status)
	}
}

func TestSwaggerSpecRoute_AbsentReturns404(t *testing.T) {
	app := newRootTestApp(t)

	status, _ := doRootRequest(t, app, swaggerSpecURL())
	if status != http.StatusNotFound {
		t.Fatalf("GET %s without spec: got %d, want 404", swaggerSpecURL(), status)
	}
}

func TestSwaggerSpecRoute_ServesSpec(t *testing.T) {
	// SendFile keeps the file handle open on Windows, so t.TempDir cleanup fails.
	dir, err := os.MkdirTemp("", "bilirec-spec-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	specPath := filepath.Join(dir, "swagger.json")
	if err := os.WriteFile(specPath, []byte(`{"swagger":"2.0"}`), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	app := fiber.New()
	registerSwaggerSpec(app, specPath)
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, swaggerSpecURL(), nil))
	if err != nil {
		t.Fatalf("GET %s: %v", swaggerSpecURL(), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: got %d, want 200", swaggerSpecURL(), resp.StatusCode)
	}
	if got := resp.Header.Get(fiber.HeaderCacheControl); got != swaggerSpecCacheControl {
		t.Fatalf("Cache-Control: got %q, want %q", got, swaggerSpecCacheControl)
	}
	if got := resp.Header.Get(fiber.HeaderContentType); got != fiber.MIMEApplicationJSONCharsetUTF8 {
		t.Fatalf("Content-Type: got %q", got)
	}

	status, body := doRootRequest(t, app, "/")
	if status != http.StatusOK || body != "OK" {
		t.Fatalf("GET / with spec present: got %d %q, want 200 OK", status, body)
	}
}
