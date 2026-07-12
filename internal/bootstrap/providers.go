package bootstrap

import (
	"context"
	"fmt"

	"github.com/google/wire"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/tidefly-oss/tidefly-plane/internal/reconciler"
	"github.com/tidefly-oss/tidefly-plane/internal/scheduler"
	"gorm.io/gorm"

	"github.com/tidefly-oss/tidefly-plane/internal/agent"
	"github.com/tidefly-oss/tidefly-plane/internal/auth"
	"github.com/tidefly-oss/tidefly-plane/internal/git"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/database"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/ingress"
	traefikingress "github.com/tidefly-oss/tidefly-plane/internal/infra/ingress/traefik"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/runtime"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/runtime/docker"
	"github.com/tidefly-oss/tidefly-plane/internal/infra/runtime/podman"
	traefikprovider "github.com/tidefly-oss/tidefly-plane/internal/infra/traefik"
	"github.com/tidefly-oss/tidefly-plane/internal/jobs"
	"github.com/tidefly-oss/tidefly-plane/internal/notification"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/ca"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/config"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/crypto"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/eventbus"
	applogger "github.com/tidefly-oss/tidefly-plane/internal/platform/logger"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/metrics"
	"github.com/tidefly-oss/tidefly-plane/internal/template"
	"github.com/tidefly-oss/tidefly-plane/internal/webhook"
)

var ProviderSet = wire.NewSet(
	ProvideConfig,
	ProvideLogger,
	ProvideDatabase,
	ProvidePgxPool,
	ProvideRuntime,
	ProvideJWTService,
	ProvideTokenStore,
	ProvideTraefikProvider,
	ProvideTraefikIngress,
	ProvideTemplateLoader,
	ProvideNotificationService,
	ProvideNotifier,
	ProvideGitService,
	ProvideWebhookService,
	ProvideReconciler,
	ProvideJobServer,
	ProvideMetricsRegistry,
	ProvideEventBus,
	ProvideCAService,
	ProvideAgentServer,
	ProvideAgentClient,
	ProvideScheduler,
	NewApp,
)

func ProvideConfig() (*config.Config, error) {
	return config.Load()
}

func ProvideLogger(cfg *config.Config) (*applogger.Logger, func(), error) {
	dbLogLevel := applogger.DBLogWarnAndAbove
	switch cfg.Logger.DBLevel {
	case "error":
		dbLogLevel = applogger.DBLogErrorAndAbove
	case "none":
		dbLogLevel = applogger.DBLogNone
	}
	log, err := applogger.New(cfg.IsDevelopment(), nil, applogger.WithDBLogLevel(dbLogLevel))
	if err != nil {
		return nil, nil, err
	}
	return log, func() {}, nil
}

func ProvideDatabase(cfg *config.Config, log *applogger.Logger) (*gorm.DB, func(), error) {
	db, err := database.Connect(cfg.Database.URL, cfg.IsDevelopment())
	if err != nil {
		return nil, nil, err
	}
	if err := database.AutoMigrate(db); err != nil {
		return nil, nil, err
	}
	db = db.Session(&gorm.Session{
		Logger: applogger.NewGORMLogger(cfg.IsDevelopment(), cfg.Logger.SlowQueryMS),
	})
	log.SetDB(db)
	return db, func() {}, nil
}

func ProvidePgxPool(cfg *config.Config) (*pgxpool.Pool, func(), error) {
	pool, err := pgxpool.New(context.Background(), cfg.Database.URL)
	if err != nil {
		return nil, nil, fmt.Errorf("pgxpool: %w", err)
	}
	if err := pool.Ping(context.Background()); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("pgxpool: ping failed: %w", err)
	}
	return pool, func() { pool.Close() }, nil
}

func ProvideRuntime(cfg *config.Config, db *gorm.DB) (runtime.Runtime, error) {
	switch runtime.RuntimeType(cfg.Runtime.Type) {
	case runtime.RuntimeDocker:
		return docker.New(cfg.Runtime.SocketPath, db)
	case runtime.RuntimePodman:
		return podman.New(cfg.Runtime.SocketPath, db)
	default:
		if d, err := docker.New(cfg.Runtime.SocketPath, db); err == nil {
			if err := d.Ping(context.Background()); err == nil {
				return d, nil
			}
		}
		if p, err := podman.New(cfg.Runtime.SocketPath, db); err == nil {
			if err := p.Ping(context.Background()); err == nil {
				return p, nil
			}
		}
		return nil, fmt.Errorf("no container runtime found: neither docker nor podman is reachable")
	}
}

func ProvideJWTService(cfg *config.Config) *auth.JWTService {
	return auth.NewJWTService(cfg.Auth.JWTSecret)
}

func ProvideTokenStore(db *gorm.DB) *auth.TokenStore {
	return auth.NewTokenStore(db)
}

func ProvideTraefikProvider(cfg *config.Config, db *gorm.DB) *traefikprovider.Provider {
	return traefikprovider.NewProvider(db, cfg.Traefik, cfg.IsDevelopment())
}

func ProvideTraefikIngress() ingress.Adapter {
	return traefikingress.NewAdapter()
}

func ProvideTemplateLoader() *template.Loader {
	return template.NewLoader()
}

func ProvideEventBus() *eventbus.Bus {
	return eventbus.New()
}

func ProvideNotificationService(db *gorm.DB, bus *eventbus.Bus) *notification.Service {
	return notification.New(db, bus)
}

func ProvideNotifier(db *gorm.DB, log *applogger.Logger) *notification.Notifier {
	return notification.NewNotifier(db, log)
}

func ProvideGitService(cfg *config.Config) *git.Service {
	return git.NewService(cfg.App.SecretKey)
}

func ProvideWebhookService(cfg *config.Config) *webhook.Service {
	return webhook.NewService(cfg.App.SecretKey)
}

func ProvideMetricsRegistry() *metrics.Registry {
	return metrics.New()
}

func ProvideReconciler(
	db *gorm.DB,
	rt runtime.Runtime,
	ing ingress.Adapter,
	notifSvc *notification.Service,
	log *applogger.Logger,
	agentClient *agent.Client,
) *reconciler.Reconciler {
	return reconciler.New(db, rt, ing, notifSvc, log, agentClient)
}

func ProvideScheduler(db *gorm.DB) *scheduler.Scheduler {
	return scheduler.New(db)
}

func ProvideJobServer(
	cfg *config.Config,
	pool *pgxpool.Pool,
	rt runtime.Runtime,
	db *gorm.DB,
	log *applogger.Logger,
	notifSvc *notification.Service,
	notifier *notification.Notifier,
	metricsReg *metrics.Registry,
	ingressAdapter ingress.Adapter,
	agentClient *agent.Client,
	sched *scheduler.Scheduler,
	rec *reconciler.Reconciler,
	bus *eventbus.Bus,
) (*jobs.Server, func(), error) {
	if !cfg.Jobs.Enabled {
		return nil, func() {}, nil
	}

	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("river migrate: acquire conn: %w", err)
	}
	defer conn.Release()

	migrator, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{})
	if err != nil {
		return nil, nil, fmt.Errorf("river migrator: %w", err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, &rivermigrate.MigrateOpts{}); err != nil {
		return nil, nil, fmt.Errorf("river migrate: %w", err)
	}

	srv, err := jobs.NewServer(pool, cfg.Jobs, rt, db, log, notifSvc, notifier, metricsReg, ingressAdapter, agentClient, sched, rec, bus)
	if err != nil {
		return nil, nil, err
	}
	return srv, func() {}, nil
}

func ProvideCAService(cfg *config.Config, db *gorm.DB) (*ca.Service, error) {
	encKey, err := crypto.KeyFromBase64(cfg.App.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("ca: invalid encryption key: %w", err)
	}
	svc := ca.New(db, encKey)
	if err := svc.Init(); err != nil {
		return nil, fmt.Errorf("ca: init failed: %w", err)
	}
	return svc, nil
}

func ProvideAgentServer(cfg *config.Config, db *gorm.DB, caService *ca.Service, bus *eventbus.Bus) *agent.Server {
	return agent.NewServer(db, caService, bus, ":"+cfg.App.AgentGRPCPort)
}

func ProvideAgentClient(srv *agent.Server) *agent.Client {
	return agent.NewClient(srv.Registry())
}
