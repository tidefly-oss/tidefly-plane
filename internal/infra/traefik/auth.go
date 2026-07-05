package traefik

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/tidefly-oss/tidefly-plane/internal/auth"
)

// ForwardAuthHandler validates a Tidefly session for Traefik's ForwardAuth
// middleware. Traefik calls this before forwarding a request to a protected
// service (e.g. the Traefik dashboard).
//
//   - 200 → authenticated. X-User-Id / X-User-Role passed upstream.
//   - 302 → browser navigation without a valid session → redirect to login.
//   - 401 → API/XHR without a valid session.
//
// Two credential sources are accepted:
//  1. Authorization: Bearer <access-jwt>  — API clients.
//  2. tfy_rt refresh cookie               — browser sessions. DB-backed, so it
//     keeps working after the 15-minute access token has expired.
func ForwardAuthHandler(jwtSvc *auth.JWTService, tokenStore *auth.TokenStore, loginURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. Bearer header (API clients / scripts).
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			if claims, err := jwtSvc.ValidateAccessToken(strings.TrimPrefix(h, "Bearer ")); err == nil {
				grant(w, claims.UserID, claims.Role)
				return
			}
		}

		// 2. Refresh cookie (browser session). Validated against the DB, so it
		//    survives access-token expiry — the user stays logged in.
		if c, err := r.Cookie(auth.RefreshCookieName); err == nil && c.Value != "" {
			if userID, err := tokenStore.ValidateRefreshToken(r.Context(), c.Value); err == nil {
				grant(w, userID, "")
				return
			}
		}

		deny(w, r, loginURL)
	}
}

func grant(w http.ResponseWriter, userID, role string) {
	w.Header().Set("X-User-Id", userID)
	if role != "" {
		w.Header().Set("X-User-Role", role)
	}
	w.WriteHeader(http.StatusOK)
}

func deny(w http.ResponseWriter, r *http.Request, loginURL string) {
	// Real browser navigation → bounce to the login page and come back.
	if loginURL != "" && wantsHTML(r) {
		dest := loginURL
		if orig := originalURL(r); orig != "" {
			dest += "?redirect=" + url.QueryEscape(orig)
		}
		http.Redirect(w, r, dest, http.StatusFound)
		return
	}
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// wantsHTML reports whether this looks like a top-level browser navigation
// (as opposed to an XHR/fetch from a SPA), so we only redirect humans.
func wantsHTML(r *http.Request) bool {
	if r.Header.Get("X-Requested-With") != "" {
		return false
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// originalURL rebuilds the request the user was trying to reach from the
// X-Forwarded-* headers Traefik attaches to the ForwardAuth subrequest.
func originalURL(r *http.Request) string {
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		return ""
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "https"
	}
	uri := r.Header.Get("X-Forwarded-Uri")
	if uri == "" {
		uri = "/"
	}
	return proto + "://" + host + uri
}
