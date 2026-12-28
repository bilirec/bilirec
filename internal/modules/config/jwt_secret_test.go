package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"go.uber.org/fx/fxtest"
)

func TestResolveJWTSecret_AutoGenerateAndPersist(t *testing.T) {
	secretDir := filepath.Join(t.TempDir(), "secrets")

	first, err := resolveJWTSecret(secretDir, "", false)
	if err != nil {
		t.Fatalf("first resolveJWTSecret: %v", err)
	}
	if len(first) != 43 {
		t.Fatalf("expected 43-char base64url secret, got len=%d", len(first))
	}
	decoded, err := base64.RawURLEncoding.DecodeString(first)
	if err != nil {
		t.Fatalf("secret is not valid base64.RawURLEncoding: %v", err)
	}
	if len(decoded) != jwtSecretRandomBytes {
		t.Fatalf("expected %d decoded bytes, got %d", jwtSecretRandomBytes, len(decoded))
	}

	secretPath := filepath.Join(secretDir, jwtSecretFileName)
	fileInfo, err := os.Stat(secretPath)
	if err != nil {
		t.Fatalf("stat %s: %v", secretPath, err)
	}
	if runtime.GOOS != "windows" {
		if perm := fileInfo.Mode().Perm(); perm != 0600 {
			t.Fatalf("expected file mode 0600, got %04o", perm)
		}
		dirInfo, err := os.Stat(secretDir)
		if err != nil {
			t.Fatalf("stat %s: %v", secretDir, err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0700 {
			t.Fatalf("expected dir mode 0700, got %04o", perm)
		}
	}

	raw, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatalf("read %s: %v", secretPath, err)
	}
	if string(raw) != first {
		t.Fatalf("file content mismatch with returned secret")
	}

	second, err := resolveJWTSecret(secretDir, "", false)
	if err != nil {
		t.Fatalf("second resolveJWTSecret: %v", err)
	}
	if second != first {
		t.Fatalf("expected persisted secret to be reused across restarts")
	}
}

func TestResolveJWTSecret_WhitespaceEnvFallsBackToFile(t *testing.T) {
	secretDir := filepath.Join(t.TempDir(), "secrets")

	secret, err := resolveJWTSecret(secretDir, "   \t\n ", false)
	if err != nil {
		t.Fatalf("resolveJWTSecret: %v", err)
	}
	if len(secret) != 43 {
		t.Fatalf("expected 43-char auto-generated secret, got len=%d", len(secret))
	}
	if _, err := os.Stat(filepath.Join(secretDir, jwtSecretFileName)); err != nil {
		t.Fatalf("expected persisted secret file: %v", err)
	}
}

func TestResolveJWTSecret_EnvOverridesAndSkipsFile(t *testing.T) {
	secretDir := filepath.Join(t.TempDir(), "secrets")
	envSecret := "my-explicit-secret-value-at-least-32-bytes"

	got, err := resolveJWTSecret(secretDir, "  "+envSecret+"\n", true)
	if err != nil {
		t.Fatalf("resolveJWTSecret: %v", err)
	}
	if got != envSecret {
		t.Fatalf("expected env secret, got %q", got)
	}
	if _, err := os.Stat(secretDir); !os.IsNotExist(err) {
		t.Fatalf("expected secret dir not to be created when JWT_SECRET env is set")
	}
}

func TestResolveJWTSecret_TrimExistingFile(t *testing.T) {
	secretDir := t.TempDir()
	secretPath := filepath.Join(secretDir, jwtSecretFileName)
	existing := strings.Repeat("a", 40)
	if err := os.WriteFile(secretPath, []byte("  "+existing+"\r\n"), 0600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	got, err := resolveJWTSecret(secretDir, "", true)
	if err != nil {
		t.Fatalf("resolveJWTSecret: %v", err)
	}
	if got != existing {
		t.Fatalf("expected trimmed existing secret, got len=%d", len(got))
	}
}

func TestResolveJWTSecret_RegeneratesEmptyFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{name: "zero-byte", content: ""},
		{name: "whitespace-only", content: "  \n\t\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			secretDir := t.TempDir()
			secretPath := filepath.Join(secretDir, jwtSecretFileName)
			if err := os.WriteFile(secretPath, []byte(tc.content), 0644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}

			got, err := resolveJWTSecret(secretDir, "", true)
			if err != nil {
				t.Fatalf("resolveJWTSecret: %v", err)
			}
			if len(got) != 43 {
				t.Fatalf("expected regenerated 43-char secret, got len=%d", len(got))
			}
			raw, err := os.ReadFile(secretPath)
			if err != nil {
				t.Fatalf("read %s: %v", secretPath, err)
			}
			if string(raw) != got {
				t.Fatalf("expected regenerated secret to be persisted")
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(secretPath)
				if err != nil {
					t.Fatalf("stat %s: %v", secretPath, err)
				}
				if perm := info.Mode().Perm(); perm != 0600 {
					t.Fatalf("expected tightened mode 0600, got %04o", perm)
				}
			}
		})
	}
}

func TestResolveJWTSecret_ProductionModeRejectsWeakAndDoesNotLeak(t *testing.T) {
	t.Run("legacy-default-from-env", func(t *testing.T) {
		secretDir := filepath.Join(t.TempDir(), "secrets")
		_, err := resolveJWTSecret(secretDir, legacyWeakJWTSecret, true)
		if err == nil {
			t.Fatal("expected error for legacy default in production mode")
		}
		if strings.Contains(err.Error(), legacyWeakJWTSecret) {
			t.Fatalf("error message must not leak secret value: %q", err.Error())
		}
	})

	t.Run("short-secret-from-env", func(t *testing.T) {
		secretDir := filepath.Join(t.TempDir(), "secrets")
		shortSecret := strings.Repeat("x", jwtSecretMinLength-1)
		_, err := resolveJWTSecret(secretDir, shortSecret, true)
		if err == nil {
			t.Fatal("expected error for <32 byte secret in production mode")
		}
		if strings.Contains(err.Error(), shortSecret) {
			t.Fatalf("error message must not leak secret value: %q", err.Error())
		}
	})

	t.Run("short-secret-from-file", func(t *testing.T) {
		secretDir := t.TempDir()
		shortSecret := "too-short-file-secret"
		if err := os.WriteFile(filepath.Join(secretDir, jwtSecretFileName), []byte(shortSecret), 0600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		_, err := resolveJWTSecret(secretDir, "", true)
		if err == nil {
			t.Fatal("expected error for short persisted secret in production mode")
		}
		if strings.Contains(err.Error(), shortSecret) {
			t.Fatalf("error message must not leak secret value: %q", err.Error())
		}
	})
}

func TestResolveJWTSecret_ProductionModeAcceptsValidAndAutoGenerated(t *testing.T) {
	t.Run("exact-min-length-env", func(t *testing.T) {
		secretDir := filepath.Join(t.TempDir(), "secrets")
		exact := strings.Repeat("k", jwtSecretMinLength)
		got, err := resolveJWTSecret(secretDir, exact, true)
		if err != nil {
			t.Fatalf("expected 32-byte secret to pass: %v", err)
		}
		if got != exact {
			t.Fatalf("secret mismatch")
		}
	})

	t.Run("auto-generated", func(t *testing.T) {
		secretDir := filepath.Join(t.TempDir(), "secrets")
		got, err := resolveJWTSecret(secretDir, "", true)
		if err != nil {
			t.Fatalf("expected auto-generated secret to pass in production mode: %v", err)
		}
		if len(got) != 43 {
			t.Fatalf("expected 43-char secret, got len=%d", len(got))
		}
	})
}

func TestResolveJWTSecret_NonProductionAllowsWeak(t *testing.T) {
	for _, secret := range []string{legacyWeakJWTSecret, "short"} {
		got, err := resolveJWTSecret(filepath.Join(t.TempDir(), "secrets"), secret, false)
		if err != nil {
			t.Fatalf("expected non-production mode to allow %q: %v", secret, err)
		}
		if got != secret {
			t.Fatalf("expected %q, got %q", secret, got)
		}
	}
}

func TestLoadOrCreateJWTSecret_Concurrent(t *testing.T) {
	secretDir := filepath.Join(t.TempDir(), "secrets")
	const workers = 16

	results := make([]string, workers)
	errs := make([]error, workers)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			s, _, err := loadOrCreateJWTSecret(secretDir)
			results[idx] = s
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if len(results[i]) != 43 {
			t.Fatalf("worker %d got unexpected length %d", i, len(results[i]))
		}
		if results[i] != results[0] {
			t.Fatalf("worker %d got divergent secret", i)
		}
	}
}

func TestGlobalReadOnlyValidate_ProductionJWTSecret(t *testing.T) {
	base := func(secret string) *GlobalReadOnly {
		return &GlobalReadOnly{config: &Config{
			BilibiliLoginMode:         "controller",
			RecordingRecoveryDuration: "preserve",
			DanmakuOutputFormat:       "jsonl",
			ProductionMode:            true,
			JwtSecret:                 secret,
		}}
	}

	if err := base(legacyWeakJWTSecret).Validate(); err == nil {
		t.Fatal("expected Validate to reject legacy default in production mode")
	}
	if err := base(strings.Repeat("z", jwtSecretMinLength-1)).Validate(); err == nil {
		t.Fatal("expected Validate to reject <32 byte secret in production mode")
	}
	if err := base(strings.Repeat("z", jwtSecretMinLength)).Validate(); err != nil {
		t.Fatalf("expected Validate to accept 32-byte secret: %v", err)
	}
}

func TestProvider_PopulatesJWTSecretBeforeStartHook(t *testing.T) {
	prev := ReadOnly
	t.Cleanup(func() { ReadOnly = prev })

	secretDir := filepath.Join(t.TempDir(), "secrets")
	t.Setenv("SECRET_DIR", secretDir)
	t.Setenv("JWT_SECRET", "")
	t.Setenv("PRODUCTION_MODE", "false")
	t.Setenv("FRONTEND_URLS", "")
	t.Setenv("FRONTEND_URL", "")
	t.Setenv("USERNAME", "")
	t.Setenv("PASSWORD", "")
	t.Setenv("VIEWER_USERNAME", "")
	t.Setenv("VIEWER_PASSWORD", "")

	lc := fxtest.NewLifecycle(t)
	cfg, err := provider(lc)
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	if len(cfg.JwtSecret) != 43 {
		t.Fatalf("expected provider to populate 43-char JwtSecret before StartHook, got len=%d", len(cfg.JwtSecret))
	}
	if cfg.JwtSecret == legacyWeakJWTSecret {
		t.Fatal("provider must not fall back to legacy weak secret")
	}
}
