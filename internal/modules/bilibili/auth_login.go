package bilibili

import (
	"context"
	"fmt"
	"os"
	"time"

	bili "github.com/CuteReimu/bilibili/v2"
)

// loadCookiesOrLogin run on startup mode
func (c *Client) loadCookiesOrLogin() error {
	defer c.syncCookies()

	if cookie, token, err := c.loadOfflineCredentials(); err == nil {
		c.SetCookiesString(cookie)
		c.wbi.WithCookies(c.GetCookies())
		c.refreshToken = token

		if acc, err := c.GetAccountInformation(); err == nil {
			log.Infof("已加载用户 Cookie：%s（mid：%d）", acc.Uname, acc.Mid)
			c.updateSession(func(as *AuthSession) {
				as.State = StatePreloaded
				as.Account = acc
				as.Error = nil
			})
			if err := c.refreshCookiesIfRequired(); err != nil {
				log.Warnf("预加载刷新检查失败：%v", err)
			}
			refreshCtx, cancel := context.WithCancel(c.ctx)
			c.updateSession(func(as *AuthSession) { as.cookieRefreshCancel = cancel })
			c.wg.Go(func() { c.refreshCookiesPeriodically(refreshCtx, 10*time.Minute) })
			return nil
		} else {
			log.Warnf("使用已加载 Cookie 获取账号信息失败：%v", err)
		}

	} else if !os.IsNotExist(err) {
		return fmt.Errorf("读取 cookie 文件失败：%v", err)
	}

	log.Info("开始哔哩哔哩登录流程")

	qrcode, err := c.GetQRCode()
	if err != nil {
		return fmt.Errorf("获取二维码失败：%v", err)
	}

	log.Info("请扫描二维码登录：")
	qrcode.Print()

	// blocking thread
	result, err := c.LoginWithQRCode(bili.LoginWithQRCodeParam{
		QrcodeKey: qrcode.QrcodeKey,
	})

	if err != nil {
		return fmt.Errorf("二维码登录失败：%v", err)
	} else if result.Code != 0 {
		return fmt.Errorf("登录失败：%s（代码 %d）", result.Message, result.Code)
	}

	if acc, err := c.GetAccountInformation(); err != nil {
		return fmt.Errorf("登录后获取账号信息失败：%v，请重试。", err)
	} else {
		log.Infof("登录成功，当前账号：%s（mid：%d）", acc.Uname, acc.Mid)
		c.updateSession(func(as *AuthSession) {
			as.State = StateAuthenticated
			as.Account = acc
			as.Error = nil
		})
	}

	if err := c.writeRefreshTokenToFile(result.RefreshToken); err != nil {
		log.Warnf("%v", err)
	}
	if err := c.writerCookiesToFile(); err != nil {
		log.Warnf("%v", err)
	}

	refreshCtx, cancel := context.WithCancel(c.ctx)
	c.updateSession(func(as *AuthSession) { as.cookieRefreshCancel = cancel })
	c.wg.Go(func() { c.refreshCookiesPeriodically(refreshCtx, 10*time.Minute) })
	return nil
}

// preloadCookies run on controller mode
func (c *Client) preloadCookies() error {
	if c.loginMode != "controller" {
		log.Warnf("在 %s 模式下调用 preloadCookies，已跳过", c.loginMode)
		return nil
	}

	cookie, token, err := c.loadOfflineCredentials()
	if err != nil {
		// If no offline credentials available, that's OK in controller mode
		// QR login will be triggered via controller endpoint
		log.Debugf("未找到离线凭据：%v", err)
		return nil
	}

	defer c.syncCookies()

	c.SetCookiesString(cookie)
	c.wbi.WithCookies(c.GetCookies())
	c.refreshToken = token

	if acc, err := c.GetAccountInformation(); err == nil {
		log.Infof("已加载用户 Cookie：%s（mid：%d）", acc.Uname, acc.Mid)
		refreshCtx, cancel := context.WithCancel(c.ctx)
		c.updateSession(func(s *AuthSession) {
			s.State = StatePreloaded
			s.Account = acc
			s.Error = nil
			s.cookieRefreshCancel = cancel
		})
		// Best effort refresh, don't fail if it doesn't work
		if err := c.refreshCookiesIfRequired(); err != nil {
			log.Debugf("预加载刷新检查失败（非阻塞）：%v", err)
		}
		c.wg.Go(func() { c.refreshCookiesPeriodically(refreshCtx, 10*time.Minute) })
		return nil
	}

	// If validation fails, log but don't fail startup
	log.Warnf("使用预加载 Cookie 获取账号信息失败：%v", err)
	return nil
}

// InitQRLogin initiates a new QR login session for controller mode (non-blocking)
// Returns a QR code payload. When reusing an existing pending QR session, only Url is populated.
// If already authenticated, starts a new login session (allowing account switching).
func (c *Client) InitQRLogin() (*bili.QRCode, error) {
	if c.loginMode != "controller" {
		log.Warnf("在 %s 模式下调用 InitQRLogin，已跳过", c.loginMode)
		return nil, ErrNotControllerMode
	}

	session := c.GetSession()
	// Allow reusing existing QR code if we're still in the awaiting/authenticating state
	if session.State == StateAwaitingQR {
		if session.QrcodeURL != "" {
			log.Debug("reusing existing QR code for pending login session")
			return &bili.QRCode{Url: session.QrcodeURL}, nil
		}
	}

	if err := c.tryBeginAuth(authOpLogin); err != nil {
		log.Warnf("无法开始二维码登录：%v", err)
		return nil, err
	}

	qrcode, err := c.GetQRCode()
	if err != nil {
		wrapped := fmt.Errorf("获取二维码失败：%v", err)
		c.updateSession(func(s *AuthSession) {
			s.State = StateFailed
			s.Error = wrapped
		})
		c.endAuth(authOpLogin)
		return nil, wrapped
	}

	session.cancelAutoRefreshCookies() // Cancel any ongoing cookie refresh from previous session, if applicable

	// Each init creates a fresh session and supersedes previous pending QR sessions.
	c.updateSession(func(s *AuthSession) {
		s.State = StateAwaitingQR
		s.QrcodeURL = qrcode.Url
		s.Error = nil
		s.cookieRefreshCancel = nil
	})

	go c.performQRLogin(qrcode.QrcodeKey)

	log.Info("请扫描二维码登录：")
	return qrcode, nil
}

// performQRLogin is called in a background goroutine to handle the blocking QR login
func (c *Client) performQRLogin(qrcodeKey string) {
	_, _, _ = c.loginSF.Do("bilibili_qr_login_"+qrcodeKey, func() (any, error) {
		defer c.endAuth(authOpLogin)

		result, err := c.LoginWithQRCode(bili.LoginWithQRCodeParam{
			QrcodeKey: qrcodeKey,
		})

		if err != nil {
			wrapped := fmt.Errorf("二维码登录出错：%v", err)
			c.updateSession(func(s *AuthSession) {
				s.State = StateFailed
				s.QrcodeURL = ""
				s.Error = wrapped
			})
			log.Errorf("二维码登录出错：%v", err)
			return nil, nil
		}

		switch result.Code {
		case 86038: // 二维码已失效
			wrapped := fmt.Errorf("登录失败：%s（代码 %d）", result.Message, result.Code)
			c.updateSession(func(s *AuthSession) {
				s.State = StateQRExpired
				s.QrcodeURL = ""
				s.Error = wrapped
			})
			log.Errorf("登录失败：%s（代码 %d）", result.Message, result.Code)
			return nil, nil
		case 0: // 成功
			// continue
		default:
			wrapped := fmt.Errorf("登录失败：%s（代码 %d）", result.Message, result.Code)
			c.updateSession(func(s *AuthSession) {
				s.State = StateFailed
				s.QrcodeURL = ""
				s.Error = wrapped
			})
			log.Errorf("登录失败：%s（代码 %d）", result.Message, result.Code)
			return nil, nil
		}

		// Successful login, save credentials and sync
		defer c.syncCookies()

		// Get account info and update state
		if acc, err := c.GetAccountInformation(); err == nil {
			refreshCtx, cancel := context.WithCancel(c.ctx)
			c.updateSession(func(s *AuthSession) {
				s.State = StateAuthenticated
				s.QrcodeURL = ""
				s.Account = acc
				s.Error = nil
				s.cookieRefreshCancel = cancel
			})

			log.Infof("登录成功，当前账号：%s（mid：%d）", acc.Uname, acc.Mid)

			if err := c.writeRefreshTokenToFile(result.RefreshToken); err != nil {
				log.Warnf("%v", err)
			}

			if err := c.writerCookiesToFile(); err != nil {
				log.Warnf("%v", err)
			}

			c.wg.Go(func() { c.refreshCookiesPeriodically(refreshCtx, 10*time.Minute) })
		} else {
			wrapped := fmt.Errorf("登录后获取账号信息失败：%v", err)
			c.updateSession(func(s *AuthSession) {
				s.State = StateFailed
				s.QrcodeURL = ""
				s.Error = wrapped
			})
			log.Errorf("登录后获取账号信息失败：%v", err)
		}

		return nil, nil
	})
}
