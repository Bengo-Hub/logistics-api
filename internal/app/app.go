package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/Bengo-Hub/httpware/tenantexport"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	eventslib "github.com/Bengo-Hub/shared-events"
	ratelimit "github.com/Bengo-Hub/shared-ratelimit"
	"github.com/bengobox/logistics-service/internal/config"
	"github.com/bengobox/logistics-service/internal/ent"
	handlers "github.com/bengobox/logistics-service/internal/http/handlers"
	router "github.com/bengobox/logistics-service/internal/http/router"
	"github.com/bengobox/logistics-service/internal/modules/consumers"
	"github.com/bengobox/logistics-service/internal/modules/dispatch"
	"github.com/bengobox/logistics-service/internal/modules/earnings"
	fleetmod "github.com/bengobox/logistics-service/internal/modules/fleet"
	"github.com/bengobox/logistics-service/internal/modules/identity"
	notifmod "github.com/bengobox/logistics-service/internal/modules/notifications"
	"github.com/bengobox/logistics-service/internal/modules/perdiem"
	rbacmod "github.com/bengobox/logistics-service/internal/modules/rbac"
	"github.com/bengobox/logistics-service/internal/modules/routing"
	shiftsmod "github.com/bengobox/logistics-service/internal/modules/shifts"
	"github.com/bengobox/logistics-service/internal/modules/tasks"
	telemetrymod "github.com/bengobox/logistics-service/internal/modules/telemetry"
	"github.com/bengobox/logistics-service/internal/modules/tenant"
	"github.com/bengobox/logistics-service/internal/modules/yearrecap"
	zonesmod "github.com/bengobox/logistics-service/internal/modules/zones"
	"github.com/bengobox/logistics-service/internal/platform/authapi"
	"github.com/bengobox/logistics-service/internal/platform/database"
	"github.com/bengobox/logistics-service/internal/platform/erp"
	"github.com/bengobox/logistics-service/internal/platform/events"
	"github.com/bengobox/logistics-service/internal/platform/marketflow"
	"github.com/bengobox/logistics-service/internal/platform/notify"
	"github.com/bengobox/logistics-service/internal/platform/subscriptions"
	"github.com/bengobox/logistics-service/internal/platform/treasury"
	"github.com/bengobox/logistics-service/internal/rolesync"
	"github.com/bengobox/logistics-service/internal/shared/logger"
)

type App struct {
	cfg                 *config.Config
	log                 *zap.Logger
	httpServer          *http.Server
	db                  *pgxpool.Pool
	entClient           *ent.Client
	cache               *redis.Client
	events              *nats.Conn
	orderConsumer       *consumers.OrderReadyConsumer
	orderCancelled      *consumers.OrderCancelledConsumer
	orderItemsChanged   *consumers.OrderItemsChangedConsumer
	transferConsumer    *consumers.TransferReadyConsumer
	tenantPurgeConsumer *consumers.TenantPurgeConsumer
	crmContactConsumer  *consumers.CRMContactConsumer
	employeeConsumer    *consumers.EmployeeConsumer
	outboxPublisher     *eventslib.Publisher
	etaUpdater          *dispatch.ETAUpdater
	batchScheduler      *dispatch.BatchScheduler
	// roleSync pushes the logistics role catalogue to auth-api in the background at start.
	roleSync *rolesync.Syncer
}

// zapRoleSyncLog adapts the role sync's log lines to zap.
func zapRoleSyncLog(log *zap.Logger) func(level, msg string, fields map[string]any) {
	return func(level, msg string, fields map[string]any) {
		zf := make([]zap.Field, 0, len(fields))
		for k, v := range fields {
			zf = append(zf, zap.Any(k, v))
		}
		switch level {
		case "error":
			log.Error(msg, zf...)
		case "warn":
			log.Warn(msg, zf...)
		default:
			log.Info(msg, zf...)
		}
	}
}

func New(ctx context.Context) (*App, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}

	log, err := logger.New(cfg.App.Env)
	if err != nil {
		return nil, fmt.Errorf("logger init: %w", err)
	}

	dbPool, err := database.NewPool(ctx, cfg.Postgres)
	if err != nil {
		return nil, fmt.Errorf("postgres init: %w", err)
	}

	redisClient, redisErr := sharedcache.NewRedis(ctx, sharedcache.RedisConfig{
		Addr: cfg.Redis.Addr, Username: cfg.Redis.Username, Password: cfg.Redis.Password,
		DB: cfg.Redis.DB, TLS: cfg.Redis.TLSRequired, DialTimeout: cfg.Redis.DialTimeout,
	})
	if redisErr != nil {
		log.Warn("redis not reachable at startup", zap.Error(redisErr))
	}
	// Scheduled jobs run once per period fleet-wide (sharedcache.ClaimPeriod).
	sharedcache.SetLeaseClient(redisClient)

	natsConn, err := events.Connect(cfg.Events)
	if err != nil {
		log.Warn("event bus connection failed", zap.Error(err))
	}
	// One cross-replica relay for every realtime hub (fleet map, dispatcher bell, task SSE).
	var relay *eventslib.Broadcaster
	if natsConn != nil {
		relay = eventslib.NewBroadcaster(log, natsConn, "logistics")
		// Drop revoked/rotated API keys from every validator on this pod at once.
		_ = eventslib.NewBroadcaster(log, natsConn, "auth").Subscribe("apikey.changed", func(m eventslib.BroadcastMessage) {
			authclient.InvalidateAPIKeyHash(string(m.Data))
		})
	}

	// Ensure logistics JetStream stream exists (for fleet events)
	if natsConn != nil {
		if streamErr := events.EnsureStream(ctx, natsConn, cfg.Events); streamErr != nil {
			log.Warn("failed to ensure logistics stream", zap.Error(streamErr))
		}
		// Ensure the cross-service "tenant.>" stream exists so the tenant.purge
		// durable can bind and the publish is retained (subscriptions-api emits it).
		if streamErr := events.EnsureTenantStream(ctx, natsConn); streamErr != nil {
			log.Warn("failed to ensure tenant stream (tenant.purge)", zap.Error(streamErr))
		}
	}

	healthHandler := handlers.NewHealthHandler(log, dbPool, redisClient, natsConn)

	// Initialize auth-service JWT validator
	var authMiddleware *authclient.AuthMiddleware
	authConfig := authclient.DefaultConfig(
		cfg.Auth.JWKSUrl,
		cfg.Auth.Issuer,
		cfg.Auth.Audience,
	)
	authConfig.CacheTTL = cfg.Auth.JWKSCacheTTL
	authConfig.RefreshInterval = cfg.Auth.JWKSRefreshInterval

	validator, err := authclient.NewValidator(authConfig)
	if err != nil {
		return nil, fmt.Errorf("auth validator init: %w", err)
	}
	if cfg.Auth.EnableAPIKeyAuth {
		apiKeyValidator := authclient.NewAPIKeyValidator(cfg.Auth.ServiceURL, nil)
		authMiddleware = authclient.NewAuthMiddlewareWithAPIKey(validator, apiKeyValidator)
	} else {
		authMiddleware = authclient.NewAuthMiddleware(validator)
	}

	sqlDB, err := sql.Open("pgx", cfg.Postgres.URL)
	if err != nil {
		return nil, fmt.Errorf("sql open for ent: %w", err)
	}
	sqlDB.SetMaxOpenConns(cfg.Postgres.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.Postgres.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(cfg.Postgres.ConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(1 * time.Minute)
	drv := entsql.OpenDB(dialect.Postgres, sqlDB)
	entClient := ent.NewClient(ent.Driver(drv))

	// Schema migrations run once per rollout in logistics-migrate (entrypoint, advisory-locked,
	// direct DSN). Running them here too, unlocked and through PgBouncer from every pod start,
	// raced the locked run on other replicas.

	subsClient := subscriptions.NewClient(subscriptions.Config{
		ServiceURL:     cfg.Subscriptions.ServiceURL,
		RequestTimeout: cfg.Subscriptions.RequestTimeout,
		APIKey:         cfg.Subscriptions.APIKey,
	})

	// logisticsEntitled is the one subscription gate: a tenant whose plan does not cover
	// logistics (subscriptions-api active_service_tags) is never provisioned here and its
	// events and S2S tasks are refused. Exempt, demo and service-charge tenants pass; a
	// subscriptions-api outage fails open, a 404 (no subscription) does not.
	logisticsEntitled := func(ctx context.Context, tenantID string) bool {
		return subsClient.ConsumerUsesService(ctx, tenantID, "logistics")
	}

	tenantSyncer := tenant.NewSyncer(entClient, cfg.Auth.ServiceURL)
	tenantSyncer.SetEntitlementGate(logisticsEntitled)

	// Publisher will be set after NATS initialization
	identitySvc := identity.NewService(entClient, tenantSyncer, nil, log)

	// Cache helper for read-heavy queries, and the zones service that owns delivery
	// areas and quotes. Created before the event subscribers so outlet moves refresh it.
	cacheAside := sharedcache.New(redisClient, log)
	zoneSvc := zonesmod.NewService(entClient, log)
	zoneSvc.SetCache(cacheAside)

	// Periodic outlet pull from auth-api: events age out of JetStream, and pins set before
	// events carried them were never sent. One replica fleet-wide runs it every 6 hours.
	outletResync := tenant.NewOutletResync(entClient, cfg.Auth.ServiceURL, log)
	outletResync.OnChange(zoneSvc.Invalidate)
	outletResync.SetEntitlementGate(logisticsEntitled)
	outletResync.Start(ctx, 6*time.Hour)

	// Subscribe to auth-service events for identity sync and outlet sync
	if natsConn != nil {
		identityEventHandler := identity.NewEventHandler(identitySvc, log)
		if err := identityEventHandler.SubscribeToAuthEvents(natsConn); err != nil {
			log.Warn("app: failed to subscribe to auth events", zap.Error(err))
		}

		// Outlet sync: mirrors auth.outlet.* events (with their map pin) into the local
		// outlets table so dispatch and delivery quotes can use outlet locations.
		outletSub := tenant.NewOutletSubscriber(entClient, log)
		outletSub.OnChange(zoneSvc.Invalidate)
		if err := outletSub.Start(natsConn); err != nil {
			log.Warn("app: failed to start outlet event subscriber", zap.Error(err))
		}

		// Tenant sync: mirrors auth.tenant.created/updated events into the local
		// tenants table so tenant metadata stays current without HTTP round-trips.
		tenantEventSub := tenant.NewTenantEventSubscriber(entClient, log)
		tenantEventSub.UseGateOf(tenantSyncer)
		if err := tenantEventSub.Start(natsConn); err != nil {
			log.Warn("app: failed to start tenant event subscriber", zap.Error(err))
		}

		subCacheSub := subscriptions.NewCacheSubscriber(redisClient, log)
		if err := subCacheSub.Start(natsConn); err != nil {
			log.Warn("app: failed to start subscription cache subscriber", zap.Error(err))
		}
	}

	// Create event publisher using shared-events outbox pattern
	var eventPublisher *events.Publisher
	var outboxPub *eventslib.Publisher
	if natsConn != nil {
		eventPublisher = events.NewPublisher(sqlDB, log)

		// Inject publisher into identity service (created before NATS init)
		identitySvc.SetPublisher(eventPublisher)

		// Start background outbox publisher
		js, jsErr := natsConn.JetStream()
		if jsErr != nil {
			log.Warn("jetstream init for outbox publisher", zap.Error(jsErr))
		} else {
			pubCfg := eventslib.DefaultPublisherConfig(js, eventPublisher.OutboxRepo(), log)
			outboxPub = eventslib.NewPublisher(pubCfg)
		}
	}

	taskSvc := tasks.NewService(entClient, log)
	taskSvc.SetPublisher(eventPublisher)
	taskSvc.SetLocker(redisClient)
	taskSvc.SetAreaTagger(zoneSvc)
	// Integration tasks need an active fleet; the answer is cached and dropped on rider changes.
	taskSvc.SetCache(cacheAside)
	taskSvc.SetEntitlementGate(logisticsEntitled)
	// Auto-assign is a tier 2 feature (auto_dispatch); background paths have no token to check.
	taskSvc.SetFeatureGate(subsClient.ConsumerHasFeature)

	// Earnings: records rider earnings on delivery completion, daily statement generation
	earningsSvc := earnings.NewService(entClient, log).WithDB(sqlDB)
	earningsSvc.SetFallbackPricer(zoneSvc.DistanceFee)
	taskSvc.SetEarningsService(earningsSvc)
	go earningsSvc.StartStatementJob(ctx)
	log.Info("app: earnings statement job started (daily)")

	fleetSvc := fleetmod.NewService(entClient, log, eventPublisher)
	// Internal riders get their SSO account from auth-api and their sign-in email from
	// notifications-api when the admin onboards them.
	fleetSvc.SetAccounts(
		authapi.NewClient(cfg.Auth.ServiceURL, cfg.Auth.InternalServiceKey, 15*time.Second),
		notify.NewClient(cfg.Notifications.ServiceURL, cfg.Notifications.APIKey, cfg.Notifications.RequestTimeout),
		cfg.Notifications.RiderAppURL,
	)
	// Treasury keeps what each vehicle cost; this service keeps no amounts.
	fleetSvc.SetBooks(treasury.NewClient(cfg.Treasury.ServiceURL, cfg.Treasury.InternalServiceKey, cfg.Treasury.RequestTimeout))
	identitySvc.SetRiderApplications(fleetSvc.Apply)
	fleetSvc.OnStatusChange(func(ctx context.Context, tenantID uuid.UUID) {
		taskSvc.InvalidateFleetGate(ctx, tenantID)
		// A tenant's shop outlets are mirrored only once it runs a fleet; pull them now.
		go func() {
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			outletResync.SyncTenantByID(sctx, tenantID)
		}()
	})
	go fleetSvc.StartStaleRiderCleanup(ctx)
	// Riders saved without an SSO account (pre-2026-10-18 onboarding stubs) get one.
	go fleetSvc.StartRiderAccountBackfill(ctx)
	// Vehicle insurance: reminders before expiry, deactivation on expiry (one replica per hour).
	go fleetSvc.StartInsuranceMonitor(ctx)

	// Auto-dispatch: find nearest rider and assign tasks automatically
	autoDispatcher := dispatch.NewAutoDispatcher(log, fleetSvc, taskSvc, redisClient)
	autoDispatcher.SetShiftSource(entClient)

	logisticsHandler := handlers.NewLogisticsHandler(log, taskSvc, fleetSvc, autoDispatcher)
	// Staff riders' per diem is an erp-api claim (erp-api owns rates, eligibility, approval).
	perDiemSvc := perdiem.NewService(entClient, erp.NewClient(cfg.ERP.ServiceURL, cfg.ERP.APIKey, cfg.ERP.RequestTimeout), log)
	logisticsHandler.SetPerDiem(perDiemSvc)
	if perDiemSvc.Enabled() {
		taskSvc.SetPerDiemRaiser(func(ctx context.Context, tenantID, taskID, memberID uuid.UUID) {
			if _, err := perDiemSvc.RaiseForTask(ctx, tenantID, taskID, memberID, 0); err != nil && !errors.Is(err, perdiem.ErrNotStaff) {
				log.Warn("per diem claim not raised", zap.String("task_id", taskID.String()), zap.Error(err))
			}
		})
	}
	logisticsHandler.SetTracker(autoDispatcher)
	// A job a rider declines goes straight to the next nearest rider when auto-assign is on.
	taskSvc.SetRedispatcher(func(ctx context.Context, tenantID, taskID uuid.UUID) {
		if err := autoDispatcher.DispatchTask(ctx, tenantID, taskID); err != nil {
			log.Warn("re-dispatch after decline failed", zap.String("task_id", taskID.String()), zap.Error(err))
		}
	})
	orderCancelledConsumer := consumers.NewOrderCancelledConsumer(log, taskSvc)

	orderConsumer := consumers.NewOrderReadyConsumer(log, taskSvc, autoDispatcher)
	transferConsumer := consumers.NewTransferReadyConsumer(log, taskSvc, autoDispatcher)

	// Tenant purge consumer: on platform-owner-confirmed dormancy purge (tenant.purge),
	// IRREVERSIBLY deletes all of the tenant's logistics data. No feature gate — a purge
	// is destructive and unconditional once its safety guards pass.
	tenantPurgeConsumer := consumers.NewTenantPurgeConsumer(log, entClient)

	// The customer copy on delivery tasks follows the CRM: cleared when the contact is deleted or
	// erased, refreshed when it changes (crm.contact.deleted / crm.contact.updated).
	crmContactConsumer := consumers.NewCRMContactConsumer(log, entClient,
		marketflow.NewClient(cfg.Marketflow.ServiceURL, cfg.Marketflow.APIKey))

	// Initialize routing engine (Valhalla primary, no fallback initially)
	valhallaProvider := routing.NewValhallaProvider(cfg.Routing.PrimaryURL, cfg.Routing.RequestTimeout)
	routingSvc := routing.NewService(valhallaProvider, nil, redisClient, cfg.Routing.CacheTTL, log)
	routingHandler := handlers.NewRoutingHandler(routingSvc, log)

	// Telemetry: GPS ingestion, stream management, Redis GEO update
	telemetrySvc := telemetrymod.NewService(log, entClient, autoDispatcher)
	telemetryHandler := handlers.NewTelemetryHandler(log, telemetrySvc, entClient)
	telemetryHandler.SetDB(sqlDB)
	go telemetrySvc.StartRetentionJob(ctx, sqlDB)

	// Fleet tracking hub: real-time WebSocket push of rider location updates to
	// dispatchers on logistics-ui's live tracking map, relayed across replicas.
	fleetTrackingHub := handlers.NewFleetTrackingHub(log, relay)
	telemetryHandler.SetFleetHub(fleetTrackingHub)
	fleetTrackingWSHandler := handlers.NewFleetTrackingWSHandler(log, fleetTrackingHub, cfg.HTTP.AllowedOrigins)

	// Notifications: dispatcher-facing operational alert feed + WebSocket push, backing
	// logistics-ui's notification bell. Wired into the auto-dispatcher and SLA monitor so a
	// task that can't auto-dispatch, or breaches its SLA, actually surfaces to a dispatcher
	// instead of only a log line.
	notifHub := notifmod.NewHub(log, relay)
	notifSvc := notifmod.NewService(log, entClient, notifHub)
	autoDispatcher.SetNotifications(notifSvc)
	taskSvc.SetNotifications(notifSvc)
	notificationsHandler := handlers.NewNotificationsHandler(log, notifSvc, notifHub, cfg.HTTP.AllowedOrigins)
	notificationsHandler.SetClient(entClient)

	// SSE hub: task status/ETA events for logistics-ui, relayed across replicas.
	sseHub := handlers.NewSSEHub(log, relay)
	sseHandler := handlers.NewSSEHandler(sseHub, log)
	taskSvc.SetSSEBroadcaster(sseHub)

	// ETA updater: periodically recalculates ETA for in-progress deliveries
	etaUpdater := dispatch.NewETAUpdater(log, entClient, routingSvc, autoDispatcher, eventPublisher, 30*time.Second)
	taskSvc.SetETATrigger(etaUpdater)

	// SLA monitor: scans for overdue tasks and publishes breach events every 5 min
	slaMonitor := tasks.NewSLAMonitor(log, entClient, eventPublisher, 5*time.Minute)
	slaMonitor.SetNotifications(notifSvc)
	go slaMonitor.Start(ctx)

	// Batch scheduler: groups nearby pending tasks for the same rider every 2 min
	batchScheduler := dispatch.NewBatchScheduler(log, entClient, autoDispatcher, 2*time.Minute)

	// Public tracking handler (no auth)
	trackingHandler := handlers.NewTrackingHandler(taskSvc, log)

	// Zone management (service created earlier so the outlet subscriber can refresh it)
	zoneSvc.SetDistanceProvider(routing.ZoneDistance{Svc: routingSvc})
	zonesHandler := handlers.NewZonesHandler(zoneSvc, log)
	geocoder := zonesmod.NewGeocoder(cfg.Routing.GeocoderURL, cfg.Routing.GeocoderUserAgent, zoneSvc, cacheAside, log)
	geocoder.SetLimiter(ratelimit.NewLimiter(redisClient, log, "logistics"))
	zonesHandler.SetGeocoder(geocoder)
	zonesHandler.SetSlugResolver(identitySvc.ResolveTenantSlug)
	zonesHandler.SetOutletSync(outletResync)

	// RBAC
	rbacRepo := rbacmod.NewEntRepository(entClient)
	rbacSvc := rbacmod.NewService(rbacRepo, log, tenantSyncer)
	rbacHandler := handlers.NewRBACHandler(log, rbacSvc, entClient)
	logisticsHandler.SetPermissionChecker(rbacSvc)

	// Initialize service config handler for platform admin + tenant settings
	serviceConfigHandler := handlers.NewServiceConfigHandler(entClient, log)

	// Distribution / KEMSA shipments
	shipmentHandler := handlers.NewShipmentHandler(entClient, log)

	// Rider shifts: the dispatcher's schedule and riders going online or offline.
	shiftSvc := shiftsmod.NewService(entClient)
	shiftHandler := handlers.NewShiftHandler(shiftSvc, log)
	logisticsHandler.SetShifts(shiftSvc)

	// Analytics KPI endpoint
	analyticsHandler := handlers.NewAnalyticsHandler(entClient, log)
	analyticsHandler.SetDB(sqlDB)
	// Year in Review: computed on request from the task tables and cached in Redis.
	analyticsHandler.SetRecap(yearrecap.NewService(yearrecap.NewStore(sqlDB), yearrecap.NewEntSettingsStore(entClient), cacheAside, log))

	earningsHandler := handlers.NewEarningsHandler(log, entClient, earningsSvc)
	earningsHandler.SetNotifications(notifSvc)

	// Wire treasury S2S client for rider payout disbursement
	treasuryClient := earnings.NewTreasuryClient(cfg.Treasury.ServiceURL, cfg.Treasury.InternalServiceKey)
	earningsHandler.SetTreasuryClient(treasuryClient)

	// Tenant backups are made from the SSO client area (auth-api collects this service's
	// /api/v1/s2s/tenant-export); the platform pg_dumpall covers disaster recovery.

	chiRouter := router.New(log, healthHandler, authMiddleware, identitySvc, logisticsHandler, routingHandler, trackingHandler, zonesHandler, rbacHandler, redisClient, cfg, cfg.HTTP.AllowedOrigins, serviceConfigHandler, earningsHandler, sseHandler, rbacSvc, telemetryHandler, shipmentHandler, shiftHandler, analyticsHandler, validator, fleetTrackingWSHandler, notificationsHandler,
		tenantexport.Handler(sqlDB, tenantexport.Options{Service: "logistics", InternalKey: cfg.Treasury.InternalServiceKey}),
		// marketflow's CRM erasure check (X-API-Key = INTERNAL_SERVICE_KEY, checked on the route).
		http.HandlerFunc(handlers.NewCRMLinksHandler(entClient, log).Referenced))

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
		Handler:           chiRouter,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	return &App{
		cfg:                 cfg,
		log:                 log,
		httpServer:          httpServer,
		db:                  dbPool,
		entClient:           entClient,
		cache:               redisClient,
		events:              natsConn,
		orderConsumer:       orderConsumer,
		orderCancelled:      orderCancelledConsumer,
		orderItemsChanged:   consumers.NewOrderItemsChangedConsumer(log, taskSvc),
		transferConsumer:    transferConsumer,
		tenantPurgeConsumer: tenantPurgeConsumer,
		crmContactConsumer:  crmContactConsumer,
		employeeConsumer:    consumers.NewEmployeeConsumer(log, fleetSvc),
		outboxPublisher:     outboxPub,
		etaUpdater:          etaUpdater,
		batchScheduler:      batchScheduler,
		roleSync: rolesync.New(rolesync.Config{AuthURL: cfg.Auth.ServiceURL, APIKey: cfg.Auth.InternalServiceKey,
			Service: "logistics", Log: zapRoleSyncLog(log.Named("rolesync"))},
			func(ctx context.Context) ([]rolesync.Role, error) { return rbacmod.SSOCatalogue(ctx, entClient) }),
	}, nil
}

func (a *App) Run(ctx context.Context) error {
	// Push the logistics role catalogue to auth-api in the background (bounded retries, never blocks).
	a.roleSync.Start(ctx)

	// Start outbox background publisher for logistics events
	if a.outboxPublisher != nil {
		go func() {
			if err := a.outboxPublisher.Start(ctx); err != nil {
				a.log.Error("outbox publisher stopped", zap.Error(err))
			}
		}()
		a.log.Info("outbox background publisher started")
	}

	// Start order.ready consumer for auto-creating delivery tasks
	if a.orderConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, order consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.orderConsumer.Start(ctx, js); err != nil {
					a.log.Error("order ready consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("order ready consumer started")
		}
	}

	// Close delivery tasks whose order ordering cancelled.
	if a.orderCancelled != nil && a.events != nil {
		if js, err := a.events.JetStream(); err == nil {
			go func() {
				if err := a.orderCancelled.Start(ctx, js); err != nil {
					a.log.Error("order cancelled consumer stopped", zap.Error(err))
				}
			}()
		}
	}

	// Staff riders who left the company get no more jobs.
	if a.employeeConsumer != nil && a.events != nil {
		if js, err := a.events.JetStream(); err == nil {
			go func() {
				if err := a.employeeConsumer.Start(ctx, js); err != nil {
					a.log.Error("employee consumer stopped", zap.Error(err))
				}
			}()
		}
	}

	// Keep delivery tasks in step with orders whose items or balance changed.
	if a.orderItemsChanged != nil && a.events != nil {
		if js, err := a.events.JetStream(); err == nil {
			go func() {
				if err := a.orderItemsChanged.Start(ctx, js); err != nil {
					a.log.Error("order items changed consumer stopped", zap.Error(err))
				}
			}()
		}
	}

	// Start transfer consumer for warehouse-to-warehouse tasks from inventory
	if a.transferConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, transfer consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.transferConsumer.Start(ctx, js); err != nil {
					a.log.Error("transfer consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("transfer consumer started (inventory.transfer.created)")
		}
	}

	// Start tenant purge consumer — deletes all tenant data on confirmed dormancy purge
	if a.tenantPurgeConsumer != nil && a.events != nil {
		js, err := a.events.JetStream()
		if err != nil {
			a.log.Warn("jetstream unavailable, tenant purge consumer not started", zap.Error(err))
		} else {
			go func() {
				if err := a.tenantPurgeConsumer.Start(ctx, js); err != nil {
					a.log.Error("tenant purge consumer stopped", zap.Error(err))
				}
			}()
			a.log.Info("tenant purge consumer started (tenant.purge)")
		}
	}

	// Keep the customer copy on delivery tasks in step with the CRM.
	if a.crmContactConsumer != nil && a.events != nil {
		if js, err := a.events.JetStream(); err == nil {
			go func() {
				if err := a.crmContactConsumer.Start(ctx, js); err != nil {
					a.log.Error("crm contact consumer stopped", zap.Error(err))
				}
			}()
		}
	}

	// Start periodic ETA updater for in-progress deliveries
	if a.etaUpdater != nil {
		go a.etaUpdater.Start(ctx)
		a.log.Info("ETA updater started")
	}

	// Start batch dispatch scheduler for grouping nearby orders
	if a.batchScheduler != nil {
		go a.batchScheduler.Start(ctx)
		a.log.Info("batch scheduler started")
	}

	a.log.Info("logistics service starting", zap.String("addr", a.httpServer.Addr))

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.httpServer.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := a.httpServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http shutdown: %w", err)
		}

		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("http server error: %w", err)
	}
}

func (a *App) Close() {
	if a.events != nil {
		if err := a.events.Drain(); err != nil {
			a.log.Warn("nats drain failed", zap.Error(err))
		}
		a.events.Close()
	}

	if a.cache != nil {
		if err := a.cache.Close(); err != nil {
			a.log.Warn("redis close failed", zap.Error(err))
		}
	}

	if a.entClient != nil {
		if err := a.entClient.Close(); err != nil {
			a.log.Warn("ent close failed", zap.Error(err))
		}
	}

	if a.db != nil {
		a.db.Close()
	}

	_ = a.log.Sync()
}
