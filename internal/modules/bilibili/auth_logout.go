package bilibili

import (
	"fmt"
	"os"
)

// Logout clears local bilibili credentials and returns the session to idle.
// It does not call bilibili's remote exit, and it does not stop ongoing recordings.
func (c *Client) Logout() error {
	if c.loginMode == "anonymous" {
		return ErrAnonymousMode
	}
	if err := c.tryBeginAuth(authOpLogout); err != nil {
		return err
	}
	defer c.endAuth(authOpLogout)
	return c.clearCredentials()
}

// clearCredentials wipes in-memory and on-disk credentials; the session always ends up idle.
func (c *Client) clearCredentials() error {
	c.credMu.Lock()
	defer c.credMu.Unlock()

	c.credEpoch.Add(1)
	c.GetSession().cancelAutoRefreshCookies()
	c.refreshToken = ""
	c.stripAuthCookies()

	removeErr := removeCredentialFile(c.cookiePath)
	if err := removeCredentialFile(c.refreshTokenPath); err != nil && removeErr == nil {
		removeErr = err
	}

	c.updateSession(func(s *AuthSession) {
		s.State = StateIdle
		s.QrcodeURL = ""
		s.Account = nil
		s.Error = nil
		s.cookieRefreshCancel = nil
	})

	return removeErr
}

func removeCredentialFile(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if err == nil || os.IsNotExist(err) {
		return nil
	}
	return fmt.Errorf("删除凭据文件 %s 失败：%v", path, err)
}
