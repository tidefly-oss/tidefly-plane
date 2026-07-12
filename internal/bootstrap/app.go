package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/tidefly-oss/tidefly-plane/internal/agent"
	"github.com/tidefly-oss/tidefly-plane/internal/auth"
	"github.com/tidefly-oss/tidefly-plane/internal/git"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/ingress"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/runtime"
	traefikprovider "github.com/tidefly-oss/tidefly-plane/internal/infra/traefik"
	"github.com/tidefly-oss/tidefly-plane/internal/jobs"
	"github.com/tidefly-oss/tidefly-plane/internal/logmon"
	middleware2 "github.com/tidefly-oss/tidefly-plane/internal/middleware"
	"github.com/tidefly-oss/tidefly-plane/internal/models"
	"github.com/tidefly-oss/tidefly-plane/internal/notification"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/ca"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/config"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/eventbus"
	applogger "github.com/tidefly-oss/tidefly-plane/internal/platform/logger"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/metrics"
	"github.com/tidefly-oss/tidefly-plane/internal/reconciler"
	"github.com/tidefly-oss/tidefly-plane/internal/system"
	"github.com/tidefly-oss/tidefly-plane/internal/template"
	"github.com/tidefly-oss/tidefly-plane/internal/webhook"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

type App struct {
	cfg             *config.Config
	log             *applogger.Logger
	rt              runtime.Runtime
	db              *gorm.DB
	jwtSvc          *auth.JWTService
	tokenStore      *auth.TokenStore
	traefikProvider *traefikprovider.Provider
	templateLd      *template.Loader
	gitSvc          *git.Service
	webhookSvc      *webhook.Service
	jobServer       *jobs.Server
	riverClient     *river.Client[pgx.Tx]
	notifSvc        *notification.Service
	notifierSvc     *notification.Notifier
	metrics         *metrics.Registry
	caService       *ca.Service
	agentSrv        *agent.Server
	agentClient     *agent.Client
	bus             *eventbus.Bus
	ingress         ingress.Adapter
	reconciler      *reconciler.Reconciler
}

func NewApp(
	cfg *config.Config,
	log *applogger.Logger,
	rt runtime.Runtime,
	db *gorm.DB,
	jwtSvc *auth.JWTService,
	tokenStore *auth.TokenStore,
	traefikProv *traefikprovider.Provider,
	templateLd *template.Loader,
	notifSvc *notification.Service,
	gitSvc *git.Service,
	webhookSvc *webhook.Service,
	jobServer *jobs.Server,
	notifierSvc *notification.Notifier,
	metricsReg *metrics.Registry,
	caService *ca.Service,
	agentSrv *agent.Server,
	agentClient *agent.Client,
	bus *eventbus.Bus,
	ingressAdapter ingress.Adapter,
) *App {
	app := &App{
		cfg:             cfg,
		log:             log,
		rt:              rt,
		db:              db,
		jwtSvc:          jwtSvc,
		tokenStore:      tokenStore,
		traefikProvider: traefikProv,
		templateLd:      templateLd,
		notifSvc:        notifSvc,
		gitSvc:          gitSvc,
		webhookSvc:      webhookSvc,
		jobServer:       jobServer,
		riverClient:     jobServer.Client(),
		notifierSvc:     notifierSvc,
		metrics:         metricsReg,
		caService:       caService,
		agentSrv:        agentSrv,
		agentClient:     agentClient,
		bus:             bus,
		ingress:         ingressAdapter,
		reconciler:      reconciler.New(db, rt, ingressAdapter, notifSvc, log, agentClient),
	}

	log.SetNotifier(
		func(ctx context.Context, sourceID, sourceName string, severity models.NotificationSeverity, msg string) error {
			return notifSvc.Upsert(ctx, sourceID, sourceName, severity, msg)
		},
		func(title, message, level string) {
			notifierSvc.Send(context.Background(), notification.Event{
				Title:   title,
				Message: message,
				Level:   level,
			})
		},
	)

	applogger.SetContextEnricher(middleware2.NewEnricher())

	return app
}

func (a *App) Run(ctx context.Context) error {
	eg, ctx := errgroup.WithContext(ctx)

	if a.cfg.Traefik.Enabled && a.cfg.Traefik.BaseDomain != "" {
		a.log.Info("app", fmt.Sprintf("traefik provider active — dashboard: https://dashboard.%s", a.cfg.Traefik.BaseDomain))
		if a.cfg.Traefik.DashboardEnabled {
			a.log.Info("app", fmt.Sprintf("traefik dashboard exposed (auth-gated): https://traefik.%s/dashboard/", a.cfg.Traefik.BaseDomain))
		}
	}

	a.startBackgroundServices(eg, ctx)

	r := a.buildRouter()
	eg.Go(func() error { return a.serveHTTP(ctx, r) })

	return eg.Wait()
}

func (a *App) startBackgroundServices(eg *errgroup.Group, ctx context.Context) {
	if a.cfg.LogWatcher.Enabled {
		watcher := logmon.New(a.rt, a.log, a.cfg.LogWatcher, a.notifSvc, a.notifierSvc)
		eg.Go(func() error { watcher.Run(ctx); return nil })
		a.log.Info("app", "container log watcher enabled")
	}

	if a.jobServer != nil {
		eg.Go(func() error { return a.jobServer.Run(ctx) })
		a.log.Info("app", fmt.Sprintf(
			"background jobs enabled (cleanup: %s, healthcheck: %s)",
			a.cfg.Jobs.CleanupCron, a.cfg.Jobs.HealthCheckCron,
		))
	}

	eg.Go(func() error { return a.reconciler.Run(ctx) })
	a.log.Info("app", "reconciler started (interval: 30s, worker-hosted services included)")

	a.caService.StartRenewalJob(ctx)
	a.log.Info("app", "CA certificate renewal job started")

	eg.Go(func() error { return a.agentSrv.Start(ctx) })
	a.log.Info("app", fmt.Sprintf("agent gRPC server listening on :%s", a.cfg.App.AgentGRPCPort))

	a.bus.StartMetricsTicker(ctx, a.metrics)
	a.log.Info("app", "WebSocket event bus started")

	system.NewHandler(a.rt, a.log, a.metrics, a.bus).StartVersionRefresh(ctx)
	a.log.Info("app", "version refresh started (interval: 20m)")
}

func (a *App) serveHTTP(ctx context.Context, r http.Handler) error {
	addr := ":" + a.cfg.App.Port
	a.log.Info("app", fmt.Sprintf("starting tidefly-plane on %s (env: %s)", addr, a.cfg.App.Env))
	a.log.Info("app", fmt.Sprintf("OpenAPI docs: http://localhost%s/docs", addr))

	srv := &http.Server{
		Addr:           addr,
		Handler:        r,
		ReadTimeout:    15 * time.Second,
		WriteTimeout:   60 * time.Second,
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.log.Error("app", "server stopped", err)
		return err
	}
	return nil
}

func (a *App) buildRouter() chi.Router {
	r := chi.NewRouter()

	r.Use(middleware2.Recover(a.log))
	r.Use(middleware2.RateLimitAPI())
	r.Use(middleware2.RequestID())
	r.Use(middleware2.CORS())
	r.Use(middleware2.SecurityHeaders())
	r.Use(middleware2.GuardDocs(a.db))
	r.Use(middleware2.RequestLogger(
		a.log, middleware2.RequestLoggerOptions{
			SlowThreshold: time.Duration(a.cfg.Logger.SlowQueryMS) * time.Millisecond,
		},
	))

	humaConfig := huma.DefaultConfig("Tidefly API", "0.0.1-alpha.1")
	humaConfig.Info.Description = "Container Management Platform"
	humaConfig.DocsRenderer = huma.DocsRendererScalar
	humaConfig.Tags = []*huma.Tag{
		{Name: "Admin", Description: "Admin operations"},
		{Name: "Agent", Description: "Worker agent management"},
		{Name: "Auth", Description: "Authentication & sessions"},
		{Name: "Backup", Description: "Backup management"},
		{Name: "Containers", Description: "Container lifecycle"},
		{Name: "Git", Description: "Git integrations"},
		{Name: "Images", Description: "Container images"},
		{Name: "Logs", Description: "Application & audit logs"},
		{Name: "Networks", Description: "Docker networks"},
		{Name: "Notifications", Description: "Notification management"},
		{Name: "Projects", Description: "Project management"},
		{Name: "System", Description: "System health & metrics"},
		{Name: "Templates", Description: "Service templates"},
		{Name: "Volumes", Description: "Docker volumes"},
		{Name: "Webhooks", Description: "Webhook configuration"},
		{Name: "Services", Description: "Manifest-based service management"},
	}

	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// Traefik HTTP Provider — kein Auth, nur intern erreichbar
	r.Get("/api/v1/internal/traefik-config", a.traefikProvider.Handler())

	// Traefik ForwardAuth — validiert Bearer ODER Refresh-Cookie. Bei fehlender
	// Browser-Session → Redirect auf die Tidefly-Login-Seite.
	loginURL := ""
	if a.cfg.Traefik.BaseDomain != "" {
		loginURL = fmt.Sprintf("https://dashboard.%s/login", a.cfg.Traefik.BaseDomain)
	}
	r.Get("/api/v1/auth/traefik", traefikprovider.ForwardAuthHandler(a.jwtSvc, a.tokenStore, loginURL))

	humaAPI := humachi.New(r, humaConfig)
	humaAPI.UseMiddleware(middleware2.InjectHumaContext())

	Register(
		humaAPI, r, a.jwtSvc, a.tokenStore, a.rt, a.db, a.log,
		a.templateLd, a.notifSvc, a.gitSvc, a.webhookSvc,
		a.riverClient, a.notifierSvc, a.metrics,
		a.caService,
		a.agentClient,
		a.bus,
		a.ingress,
		a.cfg.Traefik.BaseDomain, // cookieDomain
	)

	return r
}
