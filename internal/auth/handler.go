package auth

import (
	"net/http"
	"os"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/logger"
	"gorm.io/gorm"
)

type Handler struct {
	svc *AuthService
	log *logger.Logger
	// cookieDomain scopes the refresh cookie to the parent domain (e.g.
	// "codifystudios.de") so it is sent to every subdomain — dashboard.*,
	// traefik.*, and exposed services alike. Empty in dev → host-only cookie.
	cookieDomain string
}

// NewHandler wires db + jwt + tokenStore into AuthService and returns a Handler.
// cookieDomain is the Traefik base domain ("" in dev).
func NewHandler(db *gorm.DB, jwtSvc *JWTService, tokenStore *TokenStore, log *logger.Logger, cookieDomain string) *Handler {
	store := NewStore(db)
	svc := NewAuthService(store, jwtSvc, tokenStore)
	return &Handler{svc: svc, log: log, cookieDomain: cookieDomain}
}

// ── Token response ────────────────────────────────────────────────────────────

type tokenOutput struct {
	Body struct {
		AccessToken string    `json:"access_token"`
		TokenType   string    `json:"token_type"`
		ExpiresIn   int       `json:"expires_in"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
}

func newTokenOutput(accessToken string) *tokenOutput {
	out := &tokenOutput{}
	out.Body.AccessToken = accessToken
	out.Body.TokenType = "Bearer"
	out.Body.ExpiresIn = 15 * 60
	out.Body.ExpiresAt = time.Now().Add(15 * time.Minute)
	return out
}

// ── Cookie helpers ────────────────────────────────────────────────────────────

// RefreshCookieName is exported so the Traefik ForwardAuth handler can read the
// same cookie when validating browser sessions.
const RefreshCookieName = "tfy_rt"

func (h *Handler) setRefreshCookie(ctx huma.Context, token string) {
	ctx.AppendHeader("Set-Cookie", (&http.Cookie{
		Name:     RefreshCookieName,
		Value:    token,
		Path:     "/",
		Domain:   h.cookieDomain,
		MaxAge:   7 * 24 * 60 * 60,
		HttpOnly: true,
		Secure:   !isDev(),
		SameSite: http.SameSiteLaxMode,
	}).String())
}

func (h *Handler) clearRefreshCookie(ctx huma.Context) {
	ctx.AppendHeader("Set-Cookie", (&http.Cookie{
		Name: RefreshCookieName,
		// Path/Domain MUST match the Set-Cookie above, otherwise the browser
		// won't actually delete it. Previously Path was "/api/v1/auth", which
		// never matched the "/" cookie — logout left the cookie alive.
		Path:     "/",
		Domain:   h.cookieDomain,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !isDev(),
		SameSite: http.SameSiteLaxMode,
	}).String())
}

func getRefreshCookie(ctx huma.Context) string {
	c, _ := huma.ReadCookie(ctx, RefreshCookieName)
	if c == nil {
		return ""
	}
	return c.Value
}

func isDev() bool { return os.Getenv("APP_ENV") == "development" }
