package main

import (
	"context"
	"github.com/alvor-technologies/iag-platform-go/objectstore"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/alvor-technologies/iag-authclient"
	platformotel "github.com/alvor-technologies/iag-platform-go/otel"
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"iag-procurement/backend/internal/auditlog"
	"iag-procurement/backend/internal/cache"
	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/consumer"
	"iag-procurement/backend/internal/db"
	procevents "iag-procurement/backend/internal/events"
	"iag-procurement/backend/internal/handlers"
	"iag-procurement/backend/internal/iam"
	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/migrate"
	"iag-procurement/backend/internal/notifications"
	"iag-procurement/backend/internal/notifyclient"
	"iag-procurement/backend/internal/outbox"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
	"iag-procurement/backend/internal/signals"
)

func main() {
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	if os.Getenv("GIN_MODE") == "release" {
		gin.SetMode(gin.ReleaseMode)
	}

	// OpenTelemetry → otel-collector:4317 (non-blocking dial).
	if tp, err := platformotel.Init(ctx, platformotel.Config{
		ServiceName: cfg.ServiceName,
		Environment: cfg.Environment,
	}); err != nil {
		log.Printf("otel disabled: %v", err)
	} else {
		defer func() {
			sc, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_ = tp.Shutdown(sc)
		}()
	}

	pool, err := db.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer pool.Close()

	if cfg.AutoMigrate {
		if err := migrate.Up(ctx, pool); err != nil {
			log.Fatalf("migrate: %v", err)
		}
	} else {
		log.Printf("auto-migrate disabled — assuming schema is current")
	}

	if cfg.AuthMode == "legacy" && cfg.SeedOnStartup {
		if err := rbac.Seed(ctx, pool, cfg.DefaultAdminPassword); err != nil {
			log.Fatalf("rbac seed: %v", err)
		}
	} else if cfg.AuthMode == "legacy" {
		log.Printf("rbac seed skipped (SEED_ON_STARTUP=false)")
	} else {
		log.Printf("local rbac seed skipped (AUTH_MODE=%s — use iag-authentication groups)", cfg.AuthMode)
	}

	var verifier *authclient.Verifier
	if cfg.AuthMode == "jwt" {
		verifier = authclient.NewVerifier(cfg.JWKSURL, cfg.JWTIssuer, cfg.Audience)
		// Bounded retry, then degrade-to-background. A transient JWKS failure at
		// boot (auth service restarting, DNS blip) must NOT crash the process —
		// that turns a brief upstream hiccup into a Railway crash-loop. If the
		// initial refresh never succeeds, the background loop keeps trying and
		// auth requests fail closed (401) until keys are available.
		if err := refreshJWKSWithRetry(ctx, verifier); err != nil {
			log.Printf("procurement: jwks not ready at boot (%v) — continuing; background refresh will retry, auth fails closed until keys load", err)
		}
		go jwksRefreshLoop(verifier)
	}
	platformAuth := middleware.NewPlatformAuth(middleware.PlatformAuthOptions{
		Mode:     cfg.AuthMode,
		Verifier: verifier,
	})
	log.Printf("auth: AUTH_MODE=%s", cfg.AuthMode)

	if cfg.AuthMode == "jwt" && cfg.ServiceClientSecret != "" {
		go registerPermissionsLoop(ctx, cfg)
	} else if cfg.AuthMode == "jwt" {
		log.Printf("procurement: SERVICE_CLIENT_SECRET unset — skipping permissions registration")
	}

	rbacStore := rbac.NewStore(pool)
	var iamSvc *iam.Service
	if cfg.AuthMode == "legacy" {
		iamSvc = iam.NewService(rbacStore, []byte(cfg.JWTSecret), cfg.JWTTTL)
	}
	auditStore := auditlog.NewStore(pool)

	rdb, err := cache.New(cfg.RedisURL)
	if err != nil {
		log.Fatalf("redis: %v", err)
	}
	defer rdb.Close()

	// Build the notify dispatcher. When NOTIFICATIONS_URL is set we
	// require the OAuth2 client_credentials inputs and mint Bearer
	// tokens to call iag-notifications POST /v1/dispatch. Otherwise
	// fall back to a logging-only Noop so local dev does not need the
	// auth + notifications dependency chain running.
	var notifyDispatcher notifyclient.Dispatcher = notifyclient.Noop{}
	if cfg.NotificationsURL != "" {
		tokenURL := cfg.AuthTokenURL
		if tokenURL == "" {
			tokenURL = strings.TrimRight(cfg.JWTIssuer, "/") + "/oauth/token"
		}
		if cfg.NotificationsClientID == "" || cfg.NotificationsClientSecret == "" {
			log.Fatal("notifications: NOTIFICATIONS_URL set but NOTIFICATIONS_CLIENT_ID/SECRET missing")
		}
		auth := notifyclient.NewServiceAuth(notifyclient.ServiceAuthOptions{
			TokenURL:     tokenURL,
			ClientID:     cfg.NotificationsClientID,
			ClientSecret: cfg.NotificationsClientSecret,
			Audience:     cfg.NotificationsAudience,
		})
		notifyDispatcher = notifyclient.NewClient(cfg.NotificationsURL, auth)
		log.Printf("notifications: dispatching to %s (audience=%s)", cfg.NotificationsURL, cfg.NotificationsAudience)
	} else {
		log.Printf("notifications: NOTIFICATIONS_URL unset; using noop dispatcher (set NOTIFICATIONS_URL to send via iag-notifications)")
	}

	notifyStore := notifications.NewStore(pool)
	notifySvc := notifications.NewService(notifyStore, notifyDispatcher)
	bus := signals.NewBus()
	notifySvc.Register(bus)

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()
	startUnitsRefresher(workerCtx, cfg)

	procurementRepo := repo.NewProcurement(pool)
	procurementRepo.SetApprovalThreshold(cfg.ApprovalThreshold)
	procurementRepo.SetInvoiceVarianceTolerance(cfg.InvoiceVariancePct)
	procurementRepo.SetOverReceiptTolerance(cfg.OverReceiptPct)
	repo.SetUOMStrict(cfg.UOMStrict)
	procurementRepo.SetControls(repo.ControlsFromEnv())
	notifySvc.SetOrderFile(procurementRepo.IssuedLPOFile)

	// Contract-ending reminders (in-app only). Each (contract, end date, days)
	// is raised once however many copies of the service run this loop.
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			if n, err := procurementRepo.RemindContractsEnding(workerCtx, time.Now().UTC()); err != nil {
				if workerCtx.Err() == nil {
					log.Printf("contract reminders: %v", err)
				}
			} else if n > 0 {
				log.Printf("contract reminders: raised %d", n)
			}
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	if cfg.ApprovalChainsFromDB {
		// A chainstore that cannot start would leave approvals on a matrix
		// nobody is editing any more; refuse to start instead.
		if err := procurementRepo.UseChainStore(context.Background()); err != nil {
			log.Fatalf("approval chains: %v", err)
		}
		log.Printf("approval chains: stored chains on (APPROVAL_CHAINS_FROM_DB)")
	}

	// Daily budget period-close job: closes budgets whose period_end has passed,
	// applying the configured policy (lapse / carry). Runs once shortly after
	// boot, then every 24h, until shutdown.
	if cfg.PeriodCloseEnabled {
		go func() {
			ticker := time.NewTicker(24 * time.Hour)
			defer ticker.Stop()
			for {
				ids, err := procurementRepo.CloseBudgetPeriod(workerCtx, cfg.PeriodClosePolicy, repo.BudgetCloseFilter{DueOnly: true}, "system")
				if err != nil {
					log.Printf("budget period close: %v", err)
				} else if len(ids) > 0 {
					log.Printf("budget period close: closed %d budget(s) (policy=%s)", len(ids), cfg.PeriodClosePolicy)
				}
				select {
				case <-workerCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		log.Printf("budget period close job enabled (policy=%s)", cfg.PeriodClosePolicy)
	}

	// Budget alert email dispatcher: budget threshold and over-commitment
	// alerts are written as pending emails inside the ledger transaction; this
	// sends them after commit to BUDGET_ALERT_EMAILS (+ BUDGET_ALERT_EMAILS_<DEPT>)
	// through iag-notifications. Safe with several replicas (rows are leased).
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			if n, err := notifySvc.DispatchBudgetAlertEmails(workerCtx, 50); err != nil {
				if workerCtx.Err() == nil {
					log.Printf("budget alert emails: %v", err)
				}
			} else if n > 0 {
				log.Printf("budget alert emails: sent %d", n)
			}
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	startSupplierWorkers(workerCtx, notifySvc, procurementRepo)

	var commercialConsumer *consumer.Commercial
	var supplyChainConsumer *consumer.SupplyChain
	publisher := procevents.NewPublisher(procevents.PublisherConfig{
		Brokers: cfg.KafkaBrokers,
		Enabled: cfg.EventBusEnabled && len(cfg.KafkaBrokers) > 0,
	})
	defer func() { _ = publisher.Close() }()
	// Transactional outbox: requisition approval/rejection, invoice-received,
	// GRN-posted and vendor-upserted events are enqueued in their writing tx by
	// the repo and drained to Kafka by the publisher below, so a broker outage
	// delays delivery instead of dropping events.
	//
	// The store is wired unconditionally, and only the *drain* is gated on a
	// broker. Both used to sit behind the same condition, which inverted the
	// design: with no broker configured, enqueueRequisitionOutcome and
	// emitVendorUpserted found a nil outbox and silently returned nil, so the
	// events were never recorded at all. That dropped precisely the events the
	// outbox exists to survive — and it did so without a log line, because a
	// no-op is not an error.
	//
	// Recording is cheap and safe on its own: one row in a transaction that was
	// already committing. With no relay running the rows accumulate as a
	// backlog, and the publisher drains them when a broker is configured. There
	// is no pruning on this table, so a long-lived deployment with the bus off
	// will grow it — a backlog an operator can see and replay, which is the
	// better failure.
	outboxStore := outbox.NewStore(pool)
	procurementRepo.SetOutbox(outboxStore)
	if cfg.EventBusEnabled && len(cfg.KafkaBrokers) > 0 {
		go outbox.NewPublisher(outboxStore, publisher).Run(workerCtx)
		log.Printf("event bus: outbox publisher started")
	} else {
		log.Printf("event bus: no broker configured — events are recorded in the outbox and will be delivered once one is")
	}
	if cfg.EventBusEnabled && len(cfg.KafkaBrokers) > 0 {
		commercialConsumer = consumer.NewCommercial(consumer.Config{
			Brokers: cfg.KafkaBrokers,
			GroupID: cfg.KafkaConsumerGroup,
			Topic:   cfg.KafkaCommercialTopic,
		}, procurementRepo, bus)
		go func() {
			if err := commercialConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("commercial consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s", cfg.KafkaCommercialTopic, cfg.KafkaConsumerGroup)

		supplyChainConsumer = consumer.NewSupplyChain(consumer.Config{
			Brokers: cfg.KafkaBrokers,
			GroupID: cfg.KafkaSupplyChainGroup,
			Topic:   cfg.KafkaSupplyChainTopic,
		}, procurementRepo)
		go func() {
			if err := supplyChainConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("supply-chain consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s (party sync)", cfg.KafkaSupplyChainTopic, cfg.KafkaSupplyChainGroup)

		opsConsumer := consumer.NewOperations(consumer.OperationsConfig{
			Brokers: cfg.KafkaBrokers,
			GroupID: cfg.KafkaOperationsGroup,
			Topic:   cfg.KafkaOperationsTopic,

			LowStockRequisitions: cfg.LowStockRequisitions,
			LowStockDept:         cfg.LowStockDept,
		}, procurementRepo)
		go func() {
			if err := opsConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("operations consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s (warehouse low stock)", cfg.KafkaOperationsTopic, cfg.KafkaOperationsGroup)

		if cfg.FleetFuelBridgeEnabled {
			fleetConsumer := consumer.NewFleet(consumer.FleetConfig{
				Brokers: cfg.KafkaBrokers,
				GroupID: cfg.KafkaFleetGroup,
				Topic:   cfg.KafkaFleetTopic,
				Since:   cfg.FleetFuelSince,
			}, procurementRepo)
			go func() {
				if err := fleetConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
					log.Printf("fleet consumer stopped: %v", err)
				}
			}()
			log.Printf("event bus: consuming %s as group %s (fleet fuel requests)", cfg.KafkaFleetTopic, cfg.KafkaFleetGroup)
		}

		// Finance consumer: always on with the bus — mirrors finance.budget.upserted
		// into department envelopes. Payment writeback stays opt-in.
		financeConsumer := consumer.NewFinance(consumer.FinanceConfig{
			Brokers:          cfg.KafkaBrokers,
			GroupID:          cfg.KafkaFinanceGroup,
			Topic:            cfg.KafkaFinanceTopic,
			PaymentWriteback: cfg.FinancePaymentWritebackEnabled,
			FollowItems:      cfg.FollowItems,
		}, procurementRepo)
		go func() {
			if err := financeConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("finance consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s (finance budget mirror; paymentWriteback=%v)",
			cfg.KafkaFinanceTopic, cfg.KafkaFinanceGroup, cfg.FinancePaymentWritebackEnabled)

		// Vendor master mesh: ingest finance's party.vendor.upserted. Always on
		// whenever the event bus is up — no separate opt-in flag.
		vendorSyncConsumer := consumer.NewVendorSync(consumer.Config{
			Brokers: cfg.KafkaBrokers,
			GroupID: cfg.KafkaVendorSyncGroup,
			Topic:   cfg.KafkaFinanceTopic,
		}, procurementRepo)
		go func() {
			if err := vendorSyncConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("vendor-sync consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s (vendor master sync)", cfg.KafkaFinanceTopic, cfg.KafkaVendorSyncGroup)

		// Supplier quality advice from quality-control (qc.supplier.scorecard).
		qualityConsumer := consumer.NewQualityAdvice(consumer.Config{
			Brokers: cfg.KafkaBrokers,
			GroupID: cfg.KafkaQualityGroup,
			Topic:   cfg.KafkaQualityTopic,
		}, procurementRepo)
		go func() {
			if err := qualityConsumer.Run(workerCtx); err != nil && workerCtx.Err() == nil {
				log.Printf("quality-advice consumer stopped: %v", err)
			}
		}()
		log.Printf("event bus: consuming %s as group %s (supplier quality advice)", cfg.KafkaQualityTopic, cfg.KafkaQualityGroup)
	} else {
		log.Printf("event bus: disabled (set EVENT_BUS_ENABLED=true and KAFKA_BROKERS)")
	}

	signals.StartSubscriber(workerCtx, rdb.Redis(), cfg.SignalRedisChannel, func(ctx context.Context, e signals.Event) error {
		body := string(e.Payload)
		if len(body) > 4000 {
			body = body[:4000] + "…"
		}
		_, err := notifyStore.InsertInApp(ctx, e.Name, "Broadcast: "+e.Name, body, "info")
		return err
	})

	r := gin.New()
	r.Use(otelgin.Middleware(cfg.ServiceName))
	r.Use(gin.Logger(), gin.Recovery())

	// Object storage for attachments. Nil when unconfigured, which the
	// attachment endpoints report as 503 rather than failing at boot - the rest
	// of procurement does not depend on it.
	files := objectstore.NewS3Store(cfg.S3Endpoint, cfg.S3Region, cfg.S3Bucket,
		cfg.S3AccessKeyID, cfg.S3SecretAccessKey, cfg.S3UseSSL)
	if files == nil {
		log.Printf("attachment storage: unconfigured — uploads unavailable (set S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY)")
	} else {
		log.Printf("attachment storage: s3 bucket=%s endpoint=%s", cfg.S3Bucket, cfg.S3Endpoint)
	}

	api := handlers.NewAPI(handlers.Deps{
		Pool:          pool,
		Seed:          repo.NewSeed(pool),
		Procurement:   procurementRepo,
		Cache:         rdb,
		Config:        cfg,
		Notify:        notifySvc,
		Bus:           bus,
		IAM:           iamSvc,
		RBAC:          rbacStore,
		Audit:         auditStore,
		PlatformAuth:  platformAuth,
		Publisher:     publisher,
		Files:         files,
		HRDepartments: newHRDepartments(cfg),
	})
	api.Mount(r)

	addr := ":" + cfg.Port
	srv := &http.Server{
		Addr:              addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("%s listening on %s (env=%s, signals=%q)", cfg.ServiceName, addr, cfg.Environment, cfg.SignalRedisChannel)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	workerCancel()
	if commercialConsumer != nil {
		_ = commercialConsumer.Close()
	}
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
	// After the server drains (no more requests to audit), before the
	// deferred pool.Close.
	if err := auditStore.Close(shutdownCtx); err != nil {
		log.Printf("api audit flush: %v", err)
	}
}

// refreshJWKSWithRetry attempts the initial JWKS fetch a bounded number of
// times with linear backoff. It returns the last error so the caller can
// degrade to the background refresh loop instead of crashing the process.
func refreshJWKSWithRetry(ctx context.Context, v *authclient.Verifier) error {
	const attempts = 5
	var err error
	for i := 0; i < attempts; i++ {
		attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = v.Refresh(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i == attempts-1 {
			break // last attempt failed — don't sleep, let the caller degrade
		}
		backoff := time.Duration(i+1) * 2 * time.Second
		log.Printf("procurement: jwks refresh attempt %d/%d failed (%v) — retrying in %s", i+1, attempts, err, backoff)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return err
}

func jwksRefreshLoop(v *authclient.Verifier) {
	ticker := time.NewTicker(5 * time.Minute)
	for range ticker.C {
		if err := v.Refresh(context.Background()); err != nil {
			log.Printf("jwks refresh: %v", err)
		}
	}
}
