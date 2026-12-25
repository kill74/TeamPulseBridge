package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"teampulsebridge/services/ingestion-gateway/internal/config"
	"teampulsebridge/services/ingestion-gateway/internal/dedup"
	"teampulsebridge/services/ingestion-gateway/internal/failstore"
	"teampulsebridge/services/ingestion-gateway/internal/handlers"
	"teampulsebridge/services/ingestion-gateway/internal/httpx"
	"teampulsebridge/services/ingestion-gateway/internal/observability"
	"teampulsebridge/services/ingestion-gateway/internal/platform/resilience"
	"teampulsebridge/services/ingestion-gateway/internal/platform/storeutil"
	"teampulsebridge/services/ingestion-gateway/internal/queue"
	"teampulsebridge/services/ingestion-gateway/internal/replayaudit"
	"teampulsebridge/services/ingestion-gateway/internal/retry"
	"teampulsebridge/services/ingestion-gateway/internal/schema"
	"teampulsebridge/services/ingestion-gateway/internal/securityaudit"
)

var buildVersion = "dev"

func newPublicMux(appHandler, smokeHandler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	if smokeHandler != nil {
		mux.Handle("/ui/smoke-test", smokeHandler)
	}
	mux.Handle("/", appHandler)
	return mux
}

type deferredHandler struct {
	handler atomic.Pointer[deferredHandlerHolder]
}

type deferredHandlerHolder struct {
	h http.Handler
}

func (d *deferredHandler) set(h http.Handler) {
	d.handler.Store(&deferredHandlerHolder{h: h})
}

func (d *deferredHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if holder := d.handler.Load(); holder != nil {
		holder.h.ServeHTTP(w, r)
	}
}

type HandlerBuilder struct {
	logger       *observability.Logger
	cfg          *config.Config
	securityFn   func(req *http.Request, reason string, status int)
	limiter      httpx.RateLimiter
	stopLimiter  func()
	combinedGate *httpx.CombinedGate
}

func NewHandlerBuilder(logger *observability.Logger, cfg *config.Config, securityFn func(req *http.Request, reason string, status int)) *HandlerBuilder {
	limiter := httpx.NewIPRateLimiter(nil, time.Minute, 1024)
	return NewHandlerBuilderWithLimiter(logger, cfg, securityFn, limiter, limiter.Stop)
}

func NewHandlerBuilderWithLimiter(
	logger *observability.Logger,
	cfg *config.Config,
	securityFn func(req *http.Request, reason string, status int),
	limiter httpx.RateLimiter,
	stopLimiter func(),
) *HandlerBuilder {
	if limiter == nil {
		memoryLimiter := httpx.NewIPRateLimiter(nil, time.Minute, 1024)
		limiter = memoryLimiter
		stopLimiter = memoryLimiter.Stop
	}
	return &HandlerBuilder{
		logger:      logger,
		cfg:         cfg,
		securityFn:  securityFn,
		limiter:     limiter,
		stopLimiter: stopLimiter,
	}
}

// WithCombinedGate enables single-RTT rate-limiting (opt-in via RATE_LIMIT_COMBINED=true).
// The gate never reserves dedup keys; the handler dedups post-auth.
func (b *HandlerBuilder) WithCombinedGate(gate *httpx.CombinedGate) *HandlerBuilder {
	b.combinedGate = gate
	return b
}

func (b *HandlerBuilder) Build(publicMux http.Handler, durationHistogram metric.Float64Histogram) http.Handler {
	timeoutSec := time.Duration(b.cfg.RequestTimeoutSec) * time.Second
	maxInflight := b.cfg.HTTPMaxInflight
	if maxInflight <= 0 {
		maxInflight = 512
	}
	retryAfter := b.cfg.QueueThrottleRetryAfterSec
	if retryAfter < 1 {
		retryAfter = 2
	}
	// Correct order: Recoverer outermost (catches panics in all layers),
	// then RequestID/OTEL (span covers rate-limit/JWT cost), then AccessLog,
	// then Timeout/RateLimit/Auth innermost. Probes bypass expensive layers
	// via IsProbePath checks inside each middleware.
	//
	// When RATE_LIMIT_COMBINED=true and a Redis gate is present, the two
	// separate rate-limit middlewares are replaced by a single 1-RTT Lua
	// (general + source). Dedup stays in the handler (post-auth). Otherwise
	// the classic 2-RTT path is kept for backward compatibility.
	useCombined := b.cfg.RateLimitCombined && b.combinedGate != nil
	rateLimitMw := httpx.RateLimit(httpx.RateLimitConfig{
		Enabled:           b.cfg.RateLimitEnabled && !useCombined,
		General:           b.cfg.RateLimitRPM,
		Admin:             b.cfg.AdminRateLimitRPM,
		TrustedProxyCIDRs: b.cfg.TrustedProxyCIDRs,
		OnReject:          b.securityFn,
		Limiter:           b.limiter,
	})
	sourceLimitMw := httpx.SourceRateLimit(httpx.SourceRateLimitConfig{
		Enabled:           b.cfg.SourceRateLimitEnabled && !useCombined,
		Sources:           b.cfg.SourceRateLimits,
		Default:           b.cfg.SourceRateLimitDefault,
		TrustedProxyCIDRs: b.cfg.TrustedProxyCIDRs,
		Limiter:           b.limiter,
		OnReject: func(r *http.Request, source string, status int) {
			b.securityFn(r, "source_rate_limit_exceeded:"+source, status)
		},
	})
	combinedMw := httpx.RateLimitAndDedupCombined(b.combinedGate, httpx.CombinedGateConfig{
		Enabled:           useCombined,
		General:           b.cfg.RateLimitRPM,
		Admin:             b.cfg.AdminRateLimitRPM,
		Sources:           b.cfg.SourceRateLimits,
		SourceDefault:     b.cfg.SourceRateLimitDefault,
		TrustedProxyCIDRs: b.cfg.TrustedProxyCIDRs,
		OnReject:          b.securityFn,
	})
	return httpx.Chain(
		publicMux,
		httpx.Recoverer(b.logger.Logger),
		httpx.RequestID(),
		observability.HTTPMiddleware("ingestion-gateway"),
		httpx.AccessLog(b.logger.Logger, durationHistogram),
		httpx.MaxInflight(maxInflight, retryAfter),
		httpx.RequestTimeout(timeoutSec),
		combinedMw,
		rateLimitMw,
		sourceLimitMw,
		httpx.RequireAdminCIDRAllowlist(httpx.AdminCIDRConfig{
			Enabled:           b.cfg.AdminAuthEnabled,
			CIDRs:             b.cfg.AdminAllowCIDRs,
			TrustedProxyCIDRs: b.cfg.TrustedProxyCIDRs,
			OnReject:          b.securityFn,
		}),
		httpx.RequireAdminJWT(httpx.JWTConfig{
			Enabled:  b.cfg.AdminAuthEnabled,
			Issuer:   b.cfg.AdminJWTIssuer,
			Audience: b.cfg.AdminJWTAudience,
			Secret:   b.cfg.AdminJWTSecret,
			OnReject: b.securityFn,
		}),
		httpx.APIVersionMiddleware(httpx.APIVersionConfig{
			Enabled:    true,
			Version:    httpx.CurrentAPIVersion,
			SunsetDate: httpx.DefaultSunsetDate,
			OnVersionMismatch: func(w http.ResponseWriter, _ *http.Request, requested string) {
				http.Error(w, fmt.Sprintf("unsupported API version: %s (current: %s)", requested, httpx.CurrentAPIVersion), http.StatusNotAcceptable)
			},
		}),
		httpx.Chaos(httpx.ChaosConfig{
			Enabled:     b.cfg.ChaosEnabled,
			ErrorRate:   b.cfg.ChaosErrorRate,
			LatencyRate: b.cfg.ChaosLatencyRate,
			LatencyMin:  time.Duration(b.cfg.ChaosLatencyMinMs) * time.Millisecond,
			LatencyMax:  time.Duration(b.cfg.ChaosLatencyMaxMs) * time.Millisecond,
		}),
	)
}

func (b *HandlerBuilder) Stop() {
	if b.stopLimiter != nil {
		b.stopLimiter()
	}
}

func main() {
	os.Exit(run())
}

func run() int {
	cfg := config.LoadFromEnv()
	if err := cfg.Validate(); err != nil {
		logger := observability.NewLogger("ingestion-gateway", "unknown", buildVersion)
		logger.Error("invalid configuration", "error", err)
		return 1
	}

	logger := observability.NewLogger("ingestion-gateway", cfg.Environment, buildVersion)

	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer setupCancel()
	telemetry, err := observability.Setup(setupCtx, logger.Logger, "ingestion-gateway")
	if err != nil {
		logger.Error("telemetry setup failed", "error", err)
		return 1
	}
	defer func() {
		if telemetry == nil {
			return
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := telemetry.Shutdown(shutdownCtx); shutdownErr != nil {
			logger.Error("telemetry shutdown failed", "error", shutdownErr)
		}
	}()

	dedupTTL := time.Duration(cfg.DedupTTLSeconds) * time.Second
	if dedupTTL <= 0 {
		dedupTTL = 5 * time.Minute
	}

	var (
		failedStore        failstore.Store
		deduper            dedup.Store
		redisClient        redis.UniversalClient
		redisSingle        *redis.Client
		pgPool             *pgxpool.Pool
		replayAuditStore   replayaudit.Store
		securityAuditStore securityaudit.Store
	)

	if len(cfg.RedisClusterAddrs) > 0 {
		poolSize := cfg.RedisPoolSize
		if poolSize <= 0 {
			poolSize = 32
		}
		ioTimeoutMs := cfg.RedisIOTimeoutMs
		if ioTimeoutMs <= 0 {
			ioTimeoutMs = 100
		}
		cluster := redis.NewClusterClient(&redis.ClusterOptions{
			Addrs:        cfg.RedisClusterAddrs,
			Password:     cfg.RedisPassword,
			PoolSize:     poolSize,
			DialTimeout:  2 * time.Second,
			ReadTimeout:  time.Duration(ioTimeoutMs) * time.Millisecond,
			WriteTimeout: time.Duration(ioTimeoutMs) * time.Millisecond,
			MaxRetries:   0,
		})
		redisClient = cluster
		deduper = dedup.NewRedis(cfg.DedupEnabled, redisClient, cfg.DedupRedisPrefix, dedupTTL)
		logger.Info("using redis cluster for deduplication",
			"addrs", cfg.RedisClusterAddrs, "pool_size", poolSize)
	} else if cfg.RedisAddr != "" {
		poolSize := cfg.RedisPoolSize
		if poolSize <= 0 {
			poolSize = 32
		}
		minIdle := cfg.RedisMinIdleConns
		if minIdle <= 0 {
			minIdle = poolSize / 4
		}
		ioTimeoutMs := cfg.RedisIOTimeoutMs
		if ioTimeoutMs <= 0 {
			ioTimeoutMs = 100
		}
		redisSingle = redis.NewClient(&redis.Options{
			Addr:         cfg.RedisAddr,
			Password:     cfg.RedisPassword,
			DB:           cfg.RedisDB,
			PoolSize:     poolSize,
			MinIdleConns: minIdle,
			DialTimeout:  2 * time.Second,
			ReadTimeout:  time.Duration(ioTimeoutMs) * time.Millisecond,
			WriteTimeout: time.Duration(ioTimeoutMs) * time.Millisecond,
			// Fail fast in the hot path; dedup/rate-limit are fail-open.
			MaxRetries: 0,
		})
		redisClient = redisSingle
		deduper = dedup.NewRedis(cfg.DedupEnabled, redisClient, cfg.DedupRedisPrefix, dedupTTL)
		logger.Info("using redis for deduplication",
			"addr", cfg.RedisAddr, "pool_size", poolSize, "min_idle", minIdle)
		if err := telemetry.BindRedisPoolMetrics("ingestion-gateway", redisSingle); err != nil {
			logger.Error("redis pool metrics binding failed", "error", err)
		}
	} else {
		deduper = dedup.NewMemory(cfg.DedupEnabled, dedupTTL)
		logger.Info("using in-memory deduplication (single-instance only)")
	}

	if cfg.DatabaseURL != "" {
		poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
		if err != nil {
			logger.Error("invalid postgres config", "error", redactDSN(err.Error()))
			return 1
		}
		poolCfg.MaxConns = 20
		poolCfg.MinConns = 2
		poolCfg.MaxConnLifetime = 5 * time.Minute
		poolCfg.MaxConnIdleTime = time.Minute
		poolCfg.HealthCheckPeriod = 30 * time.Second
		// Prepared statements: avoids re-parse/planning per Save/GetByID/ListRecent.
		poolCfg.ConnConfig.RuntimeParams["statement_cache_mode"] = "prepare"
		pgCtx, pgCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer pgCancel()
		pool, err := pgxpool.NewWithConfig(pgCtx, poolCfg)
		if err != nil {
			logger.Error("failed to connect to postgres database", "error", redactDSN(err.Error()))
			return 1
		}
		defer pool.Close()
		pgPool = pool
		logger.Info("connected to postgres database", "max_conns", poolCfg.MaxConns)
	}

	if cfg.FailedStoreEnabled {
		var store failstore.Store
		if pgPool != nil {
			var err error
			store, err = failstore.NewPostgresStore(pgPool)
			if err != nil {
				logger.Error("failed event store disabled due to database error", "error", err)
			}
		} else {
			var err error
			store, err = failstore.NewFileStore(cfg.FailedStorePath)
			if err != nil {
				logger.Error("failed event store disabled due to invalid configuration",
					"path", cfg.FailedStorePath,
					"error", err,
				)
			}
		}

		if !storeutil.IsNil(store) {
			cbThreshold := cfg.CircuitBreakerThreshold
			if cbThreshold <= 0 {
				cbThreshold = 25
			}
			cbRecovery := time.Duration(cfg.CircuitBreakerRecoverySec) * time.Second
			if cbRecovery <= 0 {
				cbRecovery = 8 * time.Second
			}
			breaker := resilience.NewCircuitBreaker(cbThreshold, cbRecovery)
			cbStore := failstore.NewCircuitBreakerStore(store, breaker, logger.Logger)
			// Async wrapper: error-path fsync off the request goroutine.
			failedStore = failstore.NewAsyncStore(cbStore, 512)
		}
	}

	if cfg.ReplayAuditEnabled {
		var store replayaudit.Store
		if pgPool != nil {
			var err error
			store, err = replayaudit.NewPostgresStore(pgPool)
			if err != nil {
				logger.Error("replay audit store disabled due to database error", "error", err)
			}
		} else {
			var err error
			store, err = replayaudit.NewFileStore(cfg.ReplayAuditPath)
			if err != nil {
				logger.Error("replay audit history disabled due to invalid configuration",
					"path", cfg.ReplayAuditPath,
					"error", err,
				)
			}
		}
		if !storeutil.IsNil(store) {
			replayAuditStore = replayaudit.NewAsyncStore(store, 512)
		}
	}

	if cfg.SecurityAuditEnabled {
		var store securityaudit.Store
		if pgPool != nil {
			var err error
			store, err = securityaudit.NewPostgresStore(pgPool)
			if err != nil {
				logger.Error("security audit store disabled due to database error", "error", err)
			}
		} else {
			var err error
			store, err = securityaudit.NewFileStore(cfg.SecurityAuditPath, cfg.SecurityAuditRetentionDays)
			if err != nil {
				logger.Error("security audit stream disabled due to invalid configuration",
					"path", cfg.SecurityAuditPath,
					"retention_days", cfg.SecurityAuditRetentionDays,
					"error", err,
				)
			}
		}
		if !storeutil.IsNil(store) {
			securityAuditStore = securityaudit.NewAsyncStore(store, 1024)
		}
	}

	publisherCtx, publisherCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer publisherCancel()
	runtimePublisher, err := queue.BuildRuntimePublisher(publisherCtx, cfg, logger.Logger, queue.AsyncPublisherOptions{
		Hooks: queue.AsyncPublisherHooks{
			OnBackpressure: func(metricCtx context.Context, source, action string, _ queue.PublisherSnapshot) {
				telemetry.QueueBackpressureCounter.Add(metricCtx, 1,
					metric.WithAttributes(
						attribute.String("source", source),
						attribute.String("action", action),
					),
				)
			},
			OnPublish: func(metricCtx context.Context, source, result string, _ queue.PublisherSnapshot) {
				telemetry.QueuePublishCounter.Add(metricCtx, 1,
					metric.WithAttributes(
						attribute.String("source", source),
						attribute.String("result", result),
					),
				)
			},
			OnDLQ: func(dlqCtx context.Context, source string, body []byte, headers map[string]string, err error) {
				eventID := strings.TrimSpace(headers["X-Event-ID"])
				if deduper != nil && eventID != "" {
					deduper.Forget(source + ":" + eventID)
				}
				logger.Error("event sent to dead letter queue",
					"source", source,
					"event_id", eventID,
					"error", err,
				)
				if failedStore == nil {
					return
				}
				persistCtx, cancel := context.WithTimeout(dlqCtx, 5*time.Second)
				defer cancel()
				if _, saveErr := failedStore.Save(persistCtx, failstore.SaveInput{
					EventID: eventID,
					Source:  source,
					Reason:  "async_publish_failed",
					Headers: headers,
					Body:    body,
				}); saveErr != nil {
					logger.Error("failed to persist async publish failure",
						"source", source,
						"event_id", eventID,
						"error", saveErr,
					)
				}
			},
			OnPublishLatency: func(latencyCtx context.Context, source string, latencySec float64, failed bool) {
				if telemetry.QueuePublishLatency != nil {
					telemetry.QueuePublishLatency.Record(latencyCtx, latencySec,
						metric.WithAttributes(
							attribute.String("source", source),
							attribute.Bool("failed", failed),
						),
					)
				}
			},
		},
	})
	if err != nil {
		logger.Error("publisher initialization failed", "error", err)
		return 1
	}
	defer func() {
		if closeErr := runtimePublisher.Close(); closeErr != nil {
			logger.Error("publisher close failed", "error", closeErr)
		}
	}()
	if err := telemetry.BindQueueMetrics("ingestion-gateway", runtimePublisher); err != nil {
		logger.Error("queue telemetry binding failed", "error", err)
		return 1
	}

	if config.IsNonProdEnvironment(cfg.Environment) && pgPool == nil && (cfg.FailedStoreEnabled || cfg.ReplayAuditEnabled || cfg.SecurityAuditEnabled) {
		logger.Warn("production-like environment is using file-backed operational stores; set DATABASE_URL for durable multi-replica failed-event, replay-audit, and security-audit storage",
			"environment", cfg.Environment,
			"failed_event_store_enabled", cfg.FailedStoreEnabled,
			"replay_audit_enabled", cfg.ReplayAuditEnabled,
			"security_audit_enabled", cfg.SecurityAuditEnabled,
		)
	}

	recordSecurityEvent := func(req *http.Request, in securityaudit.SaveInput) {
		reqCtx := req.Context()
		source := strings.TrimSpace(in.Source)
		if source == "" {
			source = securitySourceFromPath(req.URL.Path)
		}
		if strings.TrimSpace(in.Outcome) == "" {
			in.Outcome = "rejected"
		}
		if strings.TrimSpace(in.Path) == "" {
			in.Path = req.URL.Path
		}
		if strings.TrimSpace(in.RequestID) == "" {
			in.RequestID = httpx.RequestIDFromContext(req.Context())
		}
		if strings.TrimSpace(in.ClientIP) == "" {
			in.ClientIP = httpx.ClientIP(req, cfg.TrustedProxyCIDRs)
		}
		in.Source = source

		// Bounded cardinality: route template, not raw path.
		route := httpx.RouteTemplate(in.Path)
		telemetry.SecurityRejectCounter.Add(reqCtx, 1,
			metric.WithAttributes(
				attribute.String("reason", in.Reason),
				attribute.String("route", route),
				attribute.Int("status", in.HTTPStatus),
				attribute.String("source", in.Source),
				attribute.String("category", in.Category),
			),
		)
		logger.Warn("security event recorded",
			"audit_stream", "security",
			"category", in.Category,
			"source", in.Source,
			"reason", in.Reason,
			"path", in.Path,
			"status", in.HTTPStatus,
			"request_id", in.RequestID,
			"client_ip", in.ClientIP,
			"actor", in.Actor,
		)

		if securityAuditStore == nil {
			return
		}
		if _, err := securityAuditStore.Save(reqCtx, in); err != nil {
			logger.Error("failed to persist security audit record",
				"category", in.Category,
				"source", in.Source,
				"reason", in.Reason,
				"path", in.Path,
				"status", in.HTTPStatus,
				"request_id", in.RequestID,
				"error", err,
			)
		}
	}

	flags := config.NewFeatureFlags()
	flags.Register("dedup.enabled", cfg.DedupEnabled)
	flags.Register("rate_limit.enabled", cfg.RateLimitEnabled)
	flags.Register("schema_validation.enabled", cfg.SchemaValidationEnabled)
	flags.Register("retry.enabled", cfg.RetryEnabled)
	flags.Register("source_rate_limit.enabled", cfg.SourceRateLimitEnabled)
	flags.Register("queue_bulkhead.enabled", cfg.QueueBulkheadEnabled)

	admin := handlers.NewAdminHandlerWithDependencies(cfg, runtimePublisher.Publisher, logger.Logger, failedStore, replayAuditStore, securityAuditStore, flags)

	var schemaValidator *schema.Validator
	if cfg.SchemaValidationEnabled {
		var err error
		schemaValidator, err = schema.NewValidator(cfg.SchemaPath)
		if err != nil {
			// Fail closed: never serve unvalidated payloads when validation
			// was explicitly requested but the validator cannot be built.
			logger.Error("schema validator initialization failed; refusing to start", "error", err)
			return 1
		}
		logger.Info("schema validation enabled", "path", cfg.SchemaPath)
	}

	h := handlers.NewWebhookHandlerWithDependencies(cfg, runtimePublisher.Publisher, logger.Logger, func(reqCtx context.Context, source string, status int) {
		telemetry.WebhookCounter.Add(reqCtx, 1,
			metric.WithAttributes(
				attribute.String("source", source),
				attribute.Int("status", status),
			),
		)
	}, deduper, failedStore, func(r *http.Request, event handlers.SecurityEvent) {
		record := handlers.SecurityAuditRecord(r, event)
		record.ClientIP = httpx.ClientIP(r, cfg.TrustedProxyCIDRs)
		recordSecurityEvent(r, record)
	}, schemaValidator)
	securityRejectFn := func(req *http.Request, reason string, status int) {
		recordSecurityEvent(req, securityaudit.SaveInput{
			Category:   "request_rejected",
			Outcome:    "rejected",
			Source:     securitySourceFromPath(req.URL.Path),
			Reason:     reason,
			Path:       req.URL.Path,
			HTTPStatus: status,
		})
	}

	var healthChecker *handlers.HealthChecker
	if redisClient != nil {
		redisHealth := handlers.NewRedisPingWrapper(func(ctx context.Context) error {
			return redisClient.Ping(ctx).Err()
		})
		healthChecker = handlers.NewHealthCheckerWithRedis(runtimePublisher.Publisher, failedStore, deduper, redisHealth)
		logger.Info("health check includes Redis connectivity monitoring")
	} else {
		healthChecker = handlers.NewHealthChecker(runtimePublisher.Publisher, failedStore, deduper)
	}

	var retryScheduler *retry.Scheduler
	if cfg.RetryEnabled && failedStore != nil {
		var leaderElection *retry.LeaderElection
		if redisClient != nil {
			hostname, _ := os.Hostname()
			if hostname == "" {
				hostname = fmt.Sprintf("instance-%d", time.Now().UnixNano())
			}
			intervalSec := cfg.RetryIntervalSec
			if intervalSec <= 0 {
				intervalSec = 10
			}
			// TTL = 3x interval so failover is fast, not the old fixed 2m stall.
			ttl := time.Duration(intervalSec*3) * time.Second
			leaderElection = retry.NewLeaderElection(redisClient, "teampulse:retry_leader", hostname, ttl)
			logger.Info("retry scheduler leader election enabled via redis", "instance_id", hostname, "ttl", ttl.String())
		}

		workers := cfg.RetryWorkers
		if workers <= 0 {
			workers = 8
		}
		retryScheduler = retry.NewScheduler(failedStore, runtimePublisher.Publisher, logger.Logger, retry.SchedulerOptions{
			MaxRetries:     cfg.RetryMaxAttempts,
			Interval:       time.Duration(cfg.RetryIntervalSec) * time.Second,
			Workers:        workers,
			LeaderElection: leaderElection,
			OnRetry: func(ctx context.Context, source string, success bool, attempt int) {
				telemetry.QueuePublishCounter.Add(ctx, 1,
					metric.WithAttributes(
						attribute.String("source", source),
						attribute.String("result", map[bool]string{true: "retry_success", false: "retry_failed"}[success]),
						attribute.Int("attempt", attempt),
					),
				)
			},
		})
		retryScheduler.Start()
		defer retryScheduler.Stop()
	}

	webhookMux := http.NewServeMux()
	webhookMux.HandleFunc("GET /{$}", handlers.ProductUI)
	webhookMux.HandleFunc("GET /assets/ui.css", handlers.ProductUIStyles)
	webhookMux.HandleFunc("GET /assets/ui.js", handlers.ProductUIScript)
	webhookMux.HandleFunc("GET /healthz", healthChecker.Healthz)
	webhookMux.HandleFunc("GET /livez", healthChecker.Livez)
	webhookMux.HandleFunc("GET /readyz", healthChecker.Readyz)
	webhookMux.Handle("GET /metrics", telemetry.MetricsHandler)
	webhookMux.HandleFunc("GET /admin/ui", admin.HandleAdminUI)
	webhookMux.HandleFunc("GET /assets/admin.css", admin.AdminUIStyles)
	webhookMux.HandleFunc("GET /assets/admin.js", admin.AdminUIScript)

	adminHandlers := map[string]http.HandlerFunc{
		"configz":               admin.Configz,
		"health-summary":        admin.HealthSummary,
		"providers/health":      admin.ProviderHealthSummary,
		"events/failed":         admin.FailedEvents,
		"events/replay-audit":   admin.ReplayAudit,
		"events/security-audit": admin.SecurityAudit,
		"flags":                 admin.FeatureFlags,
		"events/replay/batch":   admin.ReplayFailedEventsBatch,
		"events/replay":         admin.ReplayFailedEvent,
	}

	// Replay and flag mutation are state-changing: register them POST-only
	// (the handlers also reject non-POST defensively) so a stray GET can
	// never trigger a replay through caches, proxies, or link prefetchers.
	// FeatureFlags serves GET (list) and POST (update) on the same path.
	postOnlyAdminHandlers := map[string]bool{
		"events/replay":       true,
		"events/replay/batch": true,
	}

	for path, handler := range adminHandlers {
		if postOnlyAdminHandlers[path] {
			webhookMux.HandleFunc("POST /admin/"+path, handler)
			continue
		}
		webhookMux.HandleFunc("GET /admin/"+path, handler)
		if path == "flags" {
			webhookMux.HandleFunc("POST /admin/"+path, handler)
		}
	}

	httpx.RegisterVersionedRoutes(webhookMux, adminHandlers, "/api/v1/admin/")

	webhookHandlers := map[string]http.HandlerFunc{
		"slack":  h.HandleSlack,
		"teams":  h.HandleTeams,
		"github": h.HandleGitHub,
		"gitlab": h.HandleGitLab,
	}

	httpx.RegisterVersionedRoutes(webhookMux, webhookHandlers, "/api/v1/webhooks/")
	httpx.RegisterVersionedRoutes(webhookMux, webhookHandlers, "/webhooks/")

	var requestLimiter httpx.RateLimiter
	var stopRequestLimiter func()
	var redisLimiter *httpx.RedisRateLimiter
	if cfg.RateLimitBackend == "redis" {
		if redisClient == nil {
			logger.Error("redis client not initialized but RATE_LIMIT_BACKEND=redis; falling back to in-memory rate limiting")
			memoryLimiter := httpx.NewIPRateLimiter(nil, time.Minute, 1024)
			requestLimiter = memoryLimiter
			stopRequestLimiter = memoryLimiter.Stop
			logger.Warn("using in-memory request rate limiting (redis client was nil)")
		} else {
			redisLimiter = httpx.NewRedisRateLimiterWithTimeout(redisClient, cfg.RateLimitRedisPrefix, time.Minute, 50*time.Millisecond)
			requestLimiter = redisLimiter
			logger.Info("using redis-backed request rate limiting", "addr", cfg.RedisAddr, "cluster", cfg.RedisClusterAddrs, "prefix", cfg.RateLimitRedisPrefix, "timeout_ms", 50)
		}
	} else {
		memoryLimiter := httpx.NewIPRateLimiter(nil, time.Minute, 1024)
		requestLimiter = memoryLimiter
		stopRequestLimiter = memoryLimiter.Stop
		logger.Info("using in-memory request rate limiting")
	}

	handlerBuilder := NewHandlerBuilderWithLimiter(logger, &cfg, securityRejectFn, requestLimiter, stopRequestLimiter)
	if cfg.RateLimitCombined && redisLimiter != nil {
		gate := httpx.NewCombinedGate(redisLimiter, cfg.DedupRedisPrefix, dedupTTL)
		handlerBuilder.WithCombinedGate(gate)
		logger.Info("combined 1-RTT rate-limit gate enabled")
	} else if cfg.RateLimitCombined {
		logger.Warn("RATE_LIMIT_COMBINED=true but no redis limiter; falling back to 3-RTT path")
	}

	if configFile := os.Getenv("CONFIG_FILE"); configFile != "" {
		watcher, err := config.NewWatcher(cfg, logger.Logger, func(newCfg config.Config) {
			logger.Info("config file changed, applying hot-reloadable settings", "path", configFile)

			// Hot-reload log level from the freshly loaded config
			newLevel := observability.ParseLevel(newCfg.LogLevel)
			logger.SetLevel(newLevel)
			logger.Info("log level updated", "level", newLevel.String())
		})
		if err != nil {
			logger.Warn("config watcher initialization failed", "path", configFile, "error", err)
		} else {
			defer func() {
				if stopErr := watcher.Stop(); stopErr != nil {
					logger.Error("config watcher stop failed", "error", stopErr)
				}
			}()
			if err := watcher.Start(configFile); err != nil {
				logger.Warn("config watcher start failed", "path", configFile, "error", err)
			}
		}
	}

	handlerWrapper := &deferredHandler{}
	var uiSmokeProxy http.Handler
	if cfg.UISmokeTestEnabled {
		uiSmokeProxy = handlers.NewUISmokeTestProxy(handlerWrapper, cfg.TrustedProxyCIDRs)
	}
	publicMux := newPublicMux(webhookMux, uiSmokeProxy)
	handler := handlerBuilder.Build(publicMux, telemetry.HTTPDurationHistogram)
	handlerWrapper.set(handler)

	maxHeaderBytes := cfg.HTTPMaxHeaderBytes
	if maxHeaderBytes <= 0 {
		maxHeaderBytes = 8192
	}
	httpHandler := handler
	if cfg.HTTPH2CEnabled {
		// H2C (HTTP/2 cleartext) for internal mesh multiplexing. HTTP/1 stays
		// default for edge compat; enable via HTTP_H2C_ENABLED=true.
		httpHandler = newH2CHandler(handler)
		logger.Info("h2c enabled", "max_concurrent_streams", 250)
	}
	readWriteTimeout := serverReadWriteTimeout(cfg.RequestTimeoutSec)
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           httpHandler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       readWriteTimeout,
		WriteTimeout:      readWriteTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
	}

	certFile, keyFile, tlsEnabled, err := resolveTLSConfig()
	if err != nil {
		logger.Error("TLS configuration invalid; refusing plaintext fallback", "error", err)
		return 1
	}

	serverErr := make(chan error, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		if tlsEnabled {
			logger.Info("ingestion-gateway listening (TLS)", "port", cfg.Port)
			if err := srv.ListenAndServeTLS(certFile, keyFile); err != nil && err != http.ErrServerClosed {
				logger.Error("server failed", "error", err)
				serverErr <- err
			}
		} else {
			logger.Info("ingestion-gateway listening", "port", cfg.Port)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Error("server failed", "error", err)
				serverErr <- err
			}
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	shutdownErr := false
	select {
	case <-stop:
	case err := <-serverErr:
		shutdownErr = true
		logger.Error("server error triggered shutdown", "error", err)
	}
	signal.Stop(stop)

	// 30s drain (was 10s < Read/Write 15s + PubSub 5s, truncating in-flight).
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "error", err)
	}
	<-serverDone

	// Stop producers before their stores: retry scheduler may still publish
	// failures into the async stores, and the publisher drains its workers
	// (which may write audit records) before those stores close. The defers
	// registered earlier remain for early-return paths; second calls are
	// safe — Scheduler.Stop is guarded by its stopped flag and every
	// publisher closer is once-guarded (AsyncPublisher.once,
	// PubSubPublisher.closeOnce, CircuitBreaker.Close no-op, LogPublisher nil).
	if retryScheduler != nil {
		retryScheduler.Stop()
	}
	if closeErr := runtimePublisher.Close(); closeErr != nil {
		logger.Error("publisher close failed", "error", closeErr)
	}
	deduper.Stop()
	handlerBuilder.Stop()
	// Drain async audit/fail stores so buffered records persist on shutdown.
	if c, ok := failedStore.(interface{ Close() }); ok && c != nil {
		c.Close()
	}
	if c, ok := replayAuditStore.(interface{ Close() }); ok && c != nil {
		c.Close()
	}
	if c, ok := securityAuditStore.(interface{ Close() }); ok && c != nil {
		c.Close()
	}
	if redisClient != nil {
		if closeErr := redisClient.Close(); closeErr != nil {
			logger.Error("redis client close failed", "error", closeErr)
		}
	}
	if shutdownErr {
		return 1
	}
	return 0
}

// serverReadWriteTimeout derives the HTTP read/write budget from the request
// timeout: at least 15s, otherwise request timeout plus a 5s grace margin.
func serverReadWriteTimeout(requestTimeoutSec int) time.Duration {
	timeout := 15 * time.Second
	if derived := time.Duration(requestTimeoutSec)*time.Second + 5*time.Second; derived > timeout {
		timeout = derived
	}
	return timeout
}

// resolveTLSConfig applies fail-closed TLS selection: if either of
// TLS_CERT_FILE/TLS_KEY_FILE is set, both must be set and point at existing
// files. Plaintext is served only when both are unset.
func resolveTLSConfig() (certFile, keyFile string, enabled bool, err error) {
	certFile = strings.TrimSpace(os.Getenv("TLS_CERT_FILE"))
	keyFile = strings.TrimSpace(os.Getenv("TLS_KEY_FILE"))
	if certFile == "" && keyFile == "" {
		return "", "", false, nil
	}
	if certFile == "" || keyFile == "" {
		return "", "", true, errors.New("TLS_CERT_FILE and TLS_KEY_FILE must both be set")
	}
	if _, statErr := os.Stat(certFile); statErr != nil {
		return "", "", true, fmt.Errorf("TLS_CERT_FILE %q is not usable: %w", certFile, statErr)
	}
	if _, statErr := os.Stat(keyFile); statErr != nil {
		return "", "", true, fmt.Errorf("TLS_KEY_FILE %q is not usable: %w", keyFile, statErr)
	}
	return certFile, keyFile, true, nil
}

func securitySourceFromPath(path string) string {
	switch {
	case strings.HasPrefix(path, "/admin"):
		return "admin"
	case strings.HasPrefix(path, "/api/v1/webhooks/"):
		source := strings.TrimPrefix(path, "/api/v1/webhooks/")
		source = strings.Trim(source, "/")
		if source != "" {
			return source
		}
	case strings.HasPrefix(path, "/webhooks/"):
		source := strings.TrimPrefix(path, "/webhooks/")
		source = strings.Trim(source, "/")
		if source != "" {
			return source
		}
	}
	return "http"
}

func redactDSN(s string) string {
	if idx := strings.Index(s, "://"); idx != -1 {
		proto := s[:idx+3]
		rest := s[idx+3:]
		if atIdx := strings.Index(rest, "@"); atIdx != -1 {
			return proto + "[REDACTED]@" + rest[atIdx+1:]
		}
	}
	if strings.Contains(s, "password=") {
		s = regexp.MustCompile(`password=[^\s\'"]+`).ReplaceAllString(s, "password=[REDACTED]")
	}
	return s
}
