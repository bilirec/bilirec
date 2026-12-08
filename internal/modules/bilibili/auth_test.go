package bilibili

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	bili "github.com/CuteReimu/bilibili/v2"
	"github.com/go-resty/resty/v2"
)

func TestAuth_LoadOfflineCredentials_ReadSuccess(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "_cookies")
	tokenPath := filepath.Join(dir, "_refresh_token")

	wantCookie := "SESSDATA=abc; bili_jct=def"
	wantToken := "refresh-token-123"

	if err := os.WriteFile(cookiePath, []byte(wantCookie), 0600); err != nil {
		t.Fatalf("write cookie file: %v", err)
	}
	if err := os.WriteFile(tokenPath, []byte(wantToken), 0600); err != nil {
		t.Fatalf("write refresh token file: %v", err)
	}

	c := &Client{
		cookiePath:       cookiePath,
		refreshTokenPath: tokenPath,
	}

	gotCookie, gotToken, err := c.loadOfflineCredentials()
	if err != nil {
		t.Fatalf("loadOfflineCredentials should not fail: %v", err)
	}
	if gotCookie != wantCookie {
		t.Fatalf("cookie mismatch, want %q got %q", wantCookie, gotCookie)
	}
	if gotToken != wantToken {
		t.Fatalf("refresh token mismatch, want %q got %q", wantToken, gotToken)
	}
}

func TestAuth_LoadOfflineCredentials_MissingRefreshTokenReturnsError(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "_cookies")
	if err := os.WriteFile(cookiePath, []byte("SESSDATA=abc"), 0600); err != nil {
		t.Fatalf("write cookie file: %v", err)
	}

	c := &Client{
		cookiePath:       cookiePath,
		refreshTokenPath: filepath.Join(dir, "_refresh_token"),
	}

	gotCookie, gotToken, err := c.loadOfflineCredentials()
	if err == nil {
		t.Fatalf("expected error when refresh token file is missing")
	}
	if gotCookie != "SESSDATA=abc" || gotToken != "" {
		t.Fatalf("unexpected credentials, got cookie=%q token=%q", gotCookie, gotToken)
	}
}

func TestAuth_InitQRLogin_NotControllerMode(t *testing.T) {
	c := &Client{loginMode: "startup"}

	qrcode, err := c.InitQRLogin()
	if !errors.Is(err, ErrNotControllerMode) {
		t.Fatalf("expected ErrNotControllerMode, got: %v", err)
	}
	if qrcode != nil {
		t.Fatalf("expected nil qrcode when not in controller mode")
	}
}

func TestAuth_InitQRLogin_ReusesExistingQRCode(t *testing.T) {
	tests := []struct {
		name  string
		state AuthState
	}{
		{name: "awaiting_qr", state: StateAwaitingQR},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{loginMode: "controller"}
			c.session.Store(&AuthSession{
				State:     tc.state,
				QrcodeURL: "https://example.com/qr",
			})

			qrcode, err := c.InitQRLogin()
			if err != nil {
				t.Fatalf("InitQRLogin should reuse existing qrcode: %v", err)
			}
			if qrcode == nil || qrcode.Url != "https://example.com/qr" {
				t.Fatalf("expected reused qrcode url, got %#v", qrcode)
			}
		})
	}
}

func TestAuth_SyncCookieToClient_UpdateAndAppend(t *testing.T) {
	client := resty.New()
	client.Cookies = []*http.Cookie{
		{Name: "SESSDATA", Value: "old"},
	}

	syncCookieToClient(client, []*http.Cookie{
		{Name: "SESSDATA", Value: "new"},
		{Name: "bili_jct", Value: "csrf"},
	})

	if len(client.Cookies) != 2 {
		t.Fatalf("expected 2 cookies, got %d", len(client.Cookies))
	}
	if v := findCookieValue(client.Cookies, "SESSDATA"); v != "new" {
		t.Fatalf("expected updated SESSDATA cookie value 'new', got %q", v)
	}
	if v := findCookieValue(client.Cookies, "bili_jct"); v != "csrf" {
		t.Fatalf("expected appended bili_jct cookie value 'csrf', got %q", v)
	}
}

func findCookieValue(cookies []*http.Cookie, name string) string {
	for _, c := range cookies {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func newLogoutTestClient(t *testing.T) (*Client, string, string) {
	t.Helper()
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "_cookies")
	tokenPath := filepath.Join(dir, "_refresh_token")
	if err := os.WriteFile(cookiePath, []byte("SESSDATA=abc"), 0600); err != nil {
		t.Fatalf("write cookie file: %v", err)
	}
	if err := os.WriteFile(tokenPath, []byte("token"), 0600); err != nil {
		t.Fatalf("write refresh token file: %v", err)
	}

	c := &Client{
		Client:           bili.New(),
		loginMode:        "controller",
		refreshToken:     "token",
		cookiePath:       cookiePath,
		refreshTokenPath: tokenPath,
	}
	c.Resty().Cookies = []*http.Cookie{
		{Name: "SESSDATA", Value: "abc"},
		{Name: "buvid3", Value: "device"},
	}
	c.session.Store(&AuthSession{
		State:   StateAuthenticated,
		Account: &bili.AccountInformation{Mid: 1, Uname: "user"},
	})
	return c, cookiePath, tokenPath
}

func TestAuth_Logout_ClearsCredentials(t *testing.T) {
	c, cookiePath, tokenPath := newLogoutTestClient(t)

	if err := c.Logout(); err != nil {
		t.Fatalf("Logout should succeed: %v", err)
	}
	if _, err := os.Stat(cookiePath); !os.IsNotExist(err) {
		t.Fatalf("cookie file should be removed, stat err: %v", err)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("refresh token file should be removed, stat err: %v", err)
	}
	if c.refreshToken != "" {
		t.Fatalf("refresh token should be cleared, got %q", c.refreshToken)
	}
	if v := findCookieValue(c.Resty().Cookies, "SESSDATA"); v != "" {
		t.Fatalf("SESSDATA should be stripped, got %q", v)
	}
	if v := findCookieValue(c.Resty().Cookies, "buvid3"); v != "device" {
		t.Fatalf("buvid3 should be kept, got %q", v)
	}
	session := c.GetSession()
	if session.State != StateIdle || session.Account != nil {
		t.Fatalf("session should be idle without account, got %#v", session)
	}
}

func TestAuth_Logout_MissingFilesStillSucceeds(t *testing.T) {
	c, cookiePath, tokenPath := newLogoutTestClient(t)
	if err := os.Remove(cookiePath); err != nil {
		t.Fatalf("remove cookie file: %v", err)
	}
	if err := os.Remove(tokenPath); err != nil {
		t.Fatalf("remove token file: %v", err)
	}

	if err := c.Logout(); err != nil {
		t.Fatalf("Logout should succeed when files are absent: %v", err)
	}
}

func TestAuth_Logout_AnonymousModeRejected(t *testing.T) {
	c := &Client{Client: bili.New(), loginMode: "anonymous"}
	if err := c.Logout(); !errors.Is(err, ErrAnonymousMode) {
		t.Fatalf("expected ErrAnonymousMode, got: %v", err)
	}
}

func TestAuth_Logout_LoginInProgressReturnsFast(t *testing.T) {
	c, cookiePath, _ := newLogoutTestClient(t)
	if err := c.tryBeginAuth(authOpLogin); err != nil {
		t.Fatalf("tryBeginAuth login: %v", err)
	}

	if err := c.Logout(); !errors.Is(err, ErrLoginInProgress) {
		t.Fatalf("expected ErrLoginInProgress, got: %v", err)
	}
	if _, err := os.Stat(cookiePath); err != nil {
		t.Fatalf("cookie file should be untouched, stat err: %v", err)
	}
}

func TestAuth_InitQRLogin_LogoutInProgressReturnsFast(t *testing.T) {
	c := &Client{Client: bili.New(), loginMode: "controller"}
	if err := c.tryBeginAuth(authOpLogout); err != nil {
		t.Fatalf("tryBeginAuth logout: %v", err)
	}

	if _, err := c.InitQRLogin(); !errors.Is(err, ErrLogoutInProgress) {
		t.Fatalf("expected ErrLogoutInProgress, got: %v", err)
	}
}

func TestAuth_CommitRefresh_StaleEpochDiscardsWrite(t *testing.T) {
	c, cookiePath, tokenPath := newLogoutTestClient(t)
	stale := c.credEpoch.Load()
	c.credEpoch.Add(1)
	c.Resty().Cookies = append(c.Resty().Cookies, &http.Cookie{Name: "SESSDATA", Value: "stale"})

	if err := c.commitRefresh(stale, "new-token"); err != nil {
		t.Fatalf("commitRefresh should not fail on stale epoch: %v", err)
	}
	if v := findCookieValue(c.Resty().Cookies, "SESSDATA"); v != "" {
		t.Fatalf("stale refresh should strip SESSDATA, got %q", v)
	}
	if data, err := os.ReadFile(tokenPath); err != nil || string(data) != "token" {
		t.Fatalf("stale refresh token should not be written, got %q err %v", string(data), err)
	}
	if data, err := os.ReadFile(cookiePath); err != nil || string(data) != "SESSDATA=abc" {
		t.Fatalf("stale refresh should not rewrite cookie file, got %q err %v", string(data), err)
	}
}
