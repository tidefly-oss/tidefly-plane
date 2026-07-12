package traefik

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/tidefly-oss/tidefly-plane/internal/models"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/config"
	"gorm.io/gorm"
)

// Provider generates Traefik HTTP Provider configuration from the database.
// Traefik polls GET /api/v1/internal/traefik-config every 5s.
type Provider struct {
	db  *gorm.DB
	cfg config.TraefikConfig
	dev bool
}

func NewProvider(db *gorm.DB, cfg config.TraefikConfig, dev bool) *Provider {
	return &Provider{db: db, cfg: cfg, dev: dev}
}

// TraefikConfig is the full dynamic configuration returned to Traefik.
type TraefikConfig struct {
	HTTP HTTPConfig `json:"http"`
}

type HTTPConfig struct {
	Routers     map[string]Router     `json:"routers"`
	Services    map[string]Service    `json:"services"`
	Middlewares map[string]Middleware `json:"middlewares"`
}

type Router struct {
	Rule        string   `json:"rule"`
	Service     string   `json:"service"`
	EntryPoints []string `json:"entryPoints"`
	Middlewares []string `json:"middlewares,omitempty"`
	Priority    int      `json:"priority,omitempty"`
	TLS         *TLS     `json:"tls,omitempty"`
}

type TLS struct {
	CertResolver string `json:"certResolver,omitempty"`
}

type Service struct {
	LoadBalancer LoadBalancer `json:"loadBalancer"`
}

type LoadBalancer struct {
	Servers []Server `json:"servers"`
}

type Server struct {
	URL string `json:"url"`
}

type Middleware struct {
	ForwardAuth    *ForwardAuth    `json:"forwardAuth,omitempty"`
	RedirectScheme *RedirectScheme `json:"redirectScheme,omitempty"`
	RateLimit      *RateLimit      `json:"rateLimit,omitempty"`
	Headers        *Headers        `json:"headers,omitempty"`
}

type ForwardAuth struct {
	Address string `json:"address"`
}

type RedirectScheme struct {
	Scheme    string `json:"scheme"`
	Permanent bool   `json:"permanent"`
}

// RateLimit is a Traefik-native rate limit (per client IP, in-memory). It sits
// in front of the backend as volumetric flood protection — the app keeps its
// own finer-grained limits (RateLimitAPI / RateLimitAuth).
type RateLimit struct {
	Average int    `json:"average"`
	Burst   int    `json:"burst"`
	Period  string `json:"period,omitempty"`
}

// Headers sets baseline security response headers.
type Headers struct {
	STSSeconds           int64  `json:"stsSeconds,omitempty"`
	STSIncludeSubdomains bool   `json:"stsIncludeSubdomains,omitempty"`
	STSPreload           bool   `json:"stsPreload,omitempty"`
	ContentTypeNosniff   bool   `json:"contentTypeNosniff,omitempty"`
	BrowserXSSFilter     bool   `json:"browserXssFilter,omitempty"`
	ReferrerPolicy       string `json:"referrerPolicy,omitempty"`
	FrameOptionsValue    string `json:"customFrameOptionsValue,omitempty"`
}

// serviceExpose extracts expose config from ManifestJSON.
type serviceExpose struct {
	Domain string
	Port   int
}

func extractExpose(manifestJSON string) *serviceExpose {
	if manifestJSON == "" {
		return nil
	}
	var m struct {
		Spec struct {
			Expose struct {
				Domain string `json:"domain"`
				Port   int    `json:"port"`
				TLS    bool   `json:"tls"`
			} `json:"expose"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return nil
	}
	if m.Spec.Expose.Domain == "" {
		return nil
	}
	return &serviceExpose{
		Domain: m.Spec.Expose.Domain,
		Port:   m.Spec.Expose.Port,
	}
}

// Generate builds the full Traefik dynamic config from the DB.
func (p *Provider) Generate(ctx context.Context) (*TraefikConfig, error) {
	cfg := &TraefikConfig{
		HTTP: HTTPConfig{
			Routers:     make(map[string]Router),
			Services:    make(map[string]Service),
			Middlewares: make(map[string]Middleware),
		},
	}

	p.addSharedMiddlewares(cfg)

	// Dashboard routes (Tidefly UI + API + optional Traefik dashboard).
	// The Traefik dashboard is toggled live from the DB (SystemSettings), so
	// admins can switch it on/off from the UI — the next poll (<=5s) picks it up
	// without a restart. No route is generated while it's off.
	if p.cfg.Enabled && p.cfg.BaseDomain != "" {
		p.addDashboardRoutes(cfg)
		if p.dashboardEnabled(ctx) {
			p.addTraefikDashboardRoute(cfg)
		}
	}

	// Service routes from DB — parse expose config from ManifestJSON
	var services []models.Service
	if err := p.db.WithContext(ctx).
		Where("status = ? AND manifest_service = ? AND manifest_json != ''",
			models.ServiceStatusRunning, true).
		Find(&services).Error; err != nil {
		return nil, fmt.Errorf("traefik provider: list services: %w", err)
	}

	for _, svc := range services {
		expose := extractExpose(svc.ManifestJSON)
		if expose == nil {
			continue
		}

		routerID := sanitize(svc.Name)
		serviceID := routerID + "-svc"

		var upstream string
		if svc.WorkerID != "" {
			// Worker-hosted: Traefik can't resolve the container by Docker
			// network name across hosts, so route to the worker's
			// last-known IP + the dynamically assigned host port instead.
			var worker models.WorkerNode
			if err := p.db.WithContext(ctx).First(&worker, "id = ?", svc.WorkerID).Error; err != nil {
				continue // worker vanished (revoked/deleted) — skip route until reconciler catches up
			}
			if worker.LastSeenIP == "" || svc.AssignedPort == 0 {
				continue // not deployed/reachable yet — reconciler will fill this in shortly
			}
			upstream = fmt.Sprintf("http://%s:%d", worker.LastSeenIP, svc.AssignedPort)
		} else {
			upstream = fmt.Sprintf("http://%s:%d", svc.Name, expose.Port)
			if expose.Port == 0 {
				upstream = fmt.Sprintf("http://%s", svc.Name)
			}
		}

		cfg.HTTP.Routers[routerID] = Router{
			Rule:        fmt.Sprintf("Host(`%s`)", expose.Domain),
			Service:     serviceID,
			EntryPoints: p.entryPoints(),
			Middlewares: p.baseMiddlewares(),
			TLS:         p.tls(),
		}

		cfg.HTTP.Services[serviceID] = Service{
			LoadBalancer: LoadBalancer{
				Servers: []Server{{URL: upstream}},
			},
		}
	}

	return cfg, nil
}

// addSharedMiddlewares defines the reusable middlewares referenced by routers.
func (p *Provider) addSharedMiddlewares(cfg *TraefikConfig) {
	// ForwardAuth — protects the Traefik dashboard with Tidefly's session auth.
	cfg.HTTP.Middlewares["tidefly-auth"] = Middleware{
		ForwardAuth: &ForwardAuth{
			Address: "http://tidefly_backend:8181/api/v1/auth/traefik",
		},
	}

	// General rate limit — generous, absorbs volumetric floods before the
	// backend. Normal browsing / WS upgrades stay well under this.
	cfg.HTTP.Middlewares["tidefly-ratelimit"] = Middleware{
		RateLimit: &RateLimit{Average: 100, Burst: 200, Period: "1s"},
	}

	// Strict rate limit — only for the auth endpoints (login/register/refresh),
	// to slow credential stuffing / brute force at the edge.
	cfg.HTTP.Middlewares["tidefly-ratelimit-auth"] = Middleware{
		RateLimit: &RateLimit{Average: 10, Burst: 20, Period: "1s"},
	}

	// Security headers — HSTS only makes sense on TLS, so skip it in dev.
	h := &Headers{
		ContentTypeNosniff: true,
		BrowserXSSFilter:   true,
		ReferrerPolicy:     "strict-origin-when-cross-origin",
		FrameOptionsValue:  "SAMEORIGIN",
	}
	if !p.dev {
		h.STSSeconds = 31536000
		h.STSIncludeSubdomains = true
		h.STSPreload = true
	}
	cfg.HTTP.Middlewares["tidefly-headers"] = Middleware{Headers: h}
}

// baseMiddlewares is the default chain for exposed services: flood protection
// + security headers.
func (p *Provider) baseMiddlewares() []string {
	return []string{"tidefly-ratelimit", "tidefly-headers"}
}

func (p *Provider) addDashboardRoutes(cfg *TraefikConfig) {
	host := "dashboard." + p.cfg.BaseDomain
	certResolver := "letsencrypt"
	if p.cfg.ACMEStaging {
		certResolver = "letsencrypt-staging"
	}

	// Auth endpoints -> backend, with the STRICT rate limit. Higher priority so
	// it wins over the general /api router below.
	cfg.HTTP.Routers["tidefly-auth-api"] = Router{
		Rule:        fmt.Sprintf("Host(`%s`) && PathPrefix(`/api/v1/auth`)", host),
		Service:     "tidefly-backend-svc",
		EntryPoints: p.entryPoints(),
		Middlewares: []string{"tidefly-ratelimit-auth", "tidefly-headers"},
		Priority:    100,
		TLS:         p.tlsWith(certResolver),
	}

	// API + WS + docs -> backend
	cfg.HTTP.Routers["tidefly-api"] = Router{
		Rule:        fmt.Sprintf("Host(`%s`) && (PathPrefix(`/api`) || PathPrefix(`/docs`) || PathPrefix(`/openapi`))", host),
		Service:     "tidefly-backend-svc",
		EntryPoints: p.entryPoints(),
		Middlewares: p.baseMiddlewares(),
		TLS:         p.tlsWith(certResolver),
	}

	// UI -> frontend
	cfg.HTTP.Routers["tidefly-ui"] = Router{
		Rule:        fmt.Sprintf("Host(`%s`)", host),
		Service:     "tidefly-ui-svc",
		EntryPoints: p.entryPoints(),
		Middlewares: p.baseMiddlewares(),
		TLS:         p.tlsWith(certResolver),
	}

	cfg.HTTP.Services["tidefly-backend-svc"] = Service{
		LoadBalancer: LoadBalancer{
			Servers: []Server{{URL: "http://tidefly_backend:8181"}},
		},
	}

	cfg.HTTP.Services["tidefly-ui-svc"] = Service{
		LoadBalancer: LoadBalancer{
			Servers: []Server{{URL: "http://tidefly_ui:3000"}},
		},
	}
}

// dashboardEnabled reads the live toggle from SystemSettings. On any error it
// returns false — off is the safe default (dashboard stays unexposed).
func (p *Provider) dashboardEnabled(ctx context.Context) bool {
	var s models.SystemSettings
	if err := p.db.WithContext(ctx).First(&s).Error; err != nil {
		return false
	}
	return s.TraefikDashboardEnabled
}

// addTraefikDashboardRoute exposes Traefik's built-in dashboard at
// traefik.<BaseDomain>, gated behind the tidefly-auth ForwardAuth middleware.
// api@internal is a Traefik-internal service (needs --api.dashboard=true) and
// must NOT be declared in HTTP.Services.
func (p *Provider) addTraefikDashboardRoute(cfg *TraefikConfig) {
	host := "traefik." + p.cfg.BaseDomain
	certResolver := "letsencrypt"
	if p.cfg.ACMEStaging {
		certResolver = "letsencrypt-staging"
	}

	cfg.HTTP.Routers["traefik-dashboard"] = Router{
		Rule:        fmt.Sprintf("Host(`%s`)", host), // ← nur Host, kein PathPrefix
		Service:     "api@internal",
		EntryPoints: p.entryPoints(),
		Middlewares: []string{"tidefly-ratelimit", "tidefly-headers", "tidefly-auth"},
		TLS:         p.tlsWith(certResolver),
	}
}

func (p *Provider) entryPoints() []string {
	if p.dev {
		return []string{"web"}
	}
	return []string{"websecure"}
}

func (p *Provider) tls() *TLS {
	return p.tlsWith("letsencrypt")
}

func (p *Provider) tlsWith(certResolver string) *TLS {
	if p.dev {
		return nil
	}
	if p.cfg.ACMEStaging {
		certResolver = "letsencrypt-staging"
	}
	return &TLS{CertResolver: certResolver}
}

// Handler returns an HTTP handler for the Traefik HTTP Provider endpoint.
func (p *Provider) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg, err := p.Generate(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cfg)
	}
}

// Domain generates a subdomain for a service.
func Domain(cfg config.TraefikConfig, name string) string {
	if !cfg.Enabled || cfg.BaseDomain == "" {
		return ""
	}
	return fmt.Sprintf("%s.%s", sanitize(name), cfg.BaseDomain)
}

var nonAlphanumDash = regexp.MustCompile(`[^a-z0-9-]+`)

func sanitize(s string) string {
	s = strings.ToLower(s)
	s = nonAlphanumDash.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}
