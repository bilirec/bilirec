package auth

import (
	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/modules/rest"
	"github.com/bilirec/bilirec/pkg/logger"
	"github.com/gofiber/fiber/v3"
)

var log = logger.Named("auth")

type Controller struct {
	client *bilibili.Client
}

func NewController(app *fiber.App, client *bilibili.Client) *Controller {
	rc := &Controller{
		client: client,
	}

	auth := app.Group("/auth/bilibili", rest.AdminOnly)
	auth.Get("/status", rc.getStatus)
	auth.Post("/init", rc.initLogin)
	auth.Post("/logout", rc.logout)

	return rc
}

// @Summary Get bilibili authentication status
// @Description Get current bilibili authentication state and QR session info
// @Tags auth
// @Security BearerAuth
// @Accept json
// @Produce json
// @Success 200 {object} StatusResponse "Current auth status"
// @Router /auth/bilibili/status [get]
func (r *Controller) getStatus(ctx fiber.Ctx) error {
	session := r.client.GetSession()

	resp := StatusResponse{
		Authenticated: session.Account != nil,
		State:         string(session.State),
	}

	if session.Account != nil {
		resp.Account = &AccountInfo{
			Mid:   session.Account.Mid,
			Uname: session.Account.Uname,
		}
	}

	if session.QrcodeURL != "" {
		resp.QR = &QRInfo{
			URL: session.QrcodeURL,
		}
	}

	if session.Error != nil {
		resp.LastError = session.Error.Error()
	}

	return ctx.JSON(resp)
}

// @Summary Initiate bilibili QR login
// @Description Start a new QR code login session (only available in controller mode). Allows switching accounts even if already authenticated.
// @Tags auth
// @Security BearerAuth
// @Accept json
// @Produce json
// @Success 201 {object} InitLoginResponse "QR session created"
// @Failure 400 {object} InitLoginResponse "Not in controller mode"
// @Failure 409 {object} InitLoginResponse "QR login already in progress"
// @Failure 500 {object} InitLoginResponse "Failed to generate QR code or other server error"
// @Router /auth/bilibili/init [post]
func (r *Controller) initLogin(ctx fiber.Ctx) error {
	qrResp, err := r.client.InitQRLogin()
	if err != nil {
		log.Warnf("failed to init QR login: %v", err)
		var status int
		switch err {
		case bilibili.ErrNotControllerMode:
			status = fiber.StatusBadRequest
		case bilibili.ErrQRCodeLoginInProgress, bilibili.ErrLogoutInProgress:
			status = fiber.StatusConflict
		default:
			status = fiber.StatusInternalServerError
		}
		return ctx.Status(status).JSON(InitLoginResponse{
			Error: err.Error(),
		})
	}
	return ctx.Status(fiber.StatusCreated).JSON(InitLoginResponse{
		QR: &QRInfo{
			URL: qrResp.Url,
		},
	})
}

// Logout
// @Summary Logout from bilibili
// @Description Clear local bilibili cookies and refresh token, returning the session to idle
// @Tags auth
// @Security BearerAuth
// @Accept json
// @Produce json
// @Success 200 {object} StatusResponse "Logged out"
// @Failure 400 {object} InitLoginResponse "Anonymous mode has no credentials to clear"
// @Failure 409 {object} InitLoginResponse "A bilibili login is in progress"
// @Router /auth/bilibili/logout [post]
func (r *Controller) logout(ctx fiber.Ctx) error {
	if err := r.client.Logout(); err != nil {
		log.Warnf("failed to logout bilibili: %v", err)
		var status int
		switch err {
		case bilibili.ErrAnonymousMode:
			status = fiber.StatusBadRequest
		case bilibili.ErrLoginInProgress, bilibili.ErrLogoutInProgress:
			status = fiber.StatusConflict
		default:
			status = fiber.StatusInternalServerError
		}
		return ctx.Status(status).JSON(InitLoginResponse{
			Error: err.Error(),
		})
	}
	return r.getStatus(ctx)
}
