package main

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	_ "github.com/lib/pq"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/Pamawas/pamawas-reporter/config"
	"github.com/Pamawas/pamawas-reporter/handlers"
	"github.com/Pamawas/pamawas-reporter/metrics"
	"github.com/Pamawas/pamawas-reporter/middleware"
	"github.com/Pamawas/pamawas-reporter/otel"
)

func main() {
	cfg := config.Load()
	initLogger(cfg)
	printStartupBanner(loadVersion(), cfg.Port)

	// Initialize OpenTelemetry tracing
	otelShutdown, err := otel.InitTracer(otel.Config{
		ServiceName:  "pamawas-reporter",
		OTLPEndpoint: os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		Insecure:     true,
		SampleRatio:  1.0,
		Enabled:      os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "",
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to initialize OpenTelemetry")
	}
	defer func() {
		if shutdownErr := otelShutdown(context.Background()); shutdownErr != nil {
			log.Error().Err(shutdownErr).Msg("Error shutting down OpenTelemetry")
		}
	}()

	// Connect to database with retries
	log.Info().Msg("Opening database connection")
	db, err := sql.Open("postgres", cfg.DatabaseURL)
	if err != nil {
		log.Fatal().Err(err).Msg("Error opening database")
	}

	// Set up defer for database close after db is declared
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("Failed to close database connection")
		}
	}()

	log.Info().
		Str("port", cfg.Port).
		Str("environment", cfg.Environment).
		Str("log_level", cfg.LogLevel).
		Msg("Starting pamawas-reporter")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	log.Info().Int("max_attempts", 30).Msg("Waiting for database to be ready")
	var pingErr error
	for i := 0; i < 30; i++ {
		if pingErr = db.PingContext(ctx); pingErr == nil {
			break
		}
		log.Info().Int("attempt", i+1).Err(pingErr).Msg("Database not ready, retrying...")
		time.Sleep(1 * time.Second)
	}

	if finalErr := db.PingContext(ctx); finalErr != nil {
		log.Fatal().Err(finalErr).Msg("Failed to connect to database after retries")
	}

	log.Info().Msg("Connected to database successfully")

	// Database pool tuning: cap open connections, keep a small idle pool,
	// and recycle connections after 30 minutes to avoid stale connections.
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)

	// Initialize metrics
	m := metrics.NewMetrics()

	// Initialize handlers (fetchers removed - evidence enrichment now in investigator)
	h := handlers.NewHandler(db, cfg, m)

	// Re-drive report deliveries left pending or retryable by a crash or a
	// transient outage. Without this, a delivery attempt has no path back to
	// the sender after its generation-time goroutine returns.
	h.Reporter().StartDeliveryRetryWorker(0)

	// Create router
	r := http.NewServeMux()

	// Health endpoints at root (for k8s probes)
	r.HandleFunc("/healthz", h.HealthHandler)
	r.HandleFunc("/ready", h.ReadyHandler)

	// V1 API endpoints
	r.HandleFunc("/api/v1/reports", h.ReportHandler)
	r.HandleFunc("/api/v1/status", h.StatusHandler)
	r.HandleFunc("/api/v1/alerts/resolved", h.AlertResolvedHandler)
	r.HandleFunc("/api/v1/alerts", h.AlertHandler)
	r.HandleFunc("/api/v1/verification-reports", h.VerifyReportHandler)
	r.HandleFunc("/api/v1/retry-stalled-deliveries", h.RetryStalledDeliveriesHandler)
	r.HandleFunc("GET /api/v1/incidents/{id}/findings", h.IncidentFindingsHandler)
	registerMetricsRoutes(r, h.MetricsHandler())

	// Wrap router with middleware
	var handler http.Handler = r
	handler = middleware.RateLimitMiddleware("pamawas-reporter", map[string]middleware.RouteLimit{
		"/api/v1/reports":                  {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
		"/api/v1/alerts/resolved":          {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
		"/api/v1/alerts":                   {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
		"/api/v1/verification-reports":     {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
		"/api/v1/retry-stalled-deliveries": {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
		"/api/v1/status":                   {RPS: cfg.RateLimitRPS, Burst: cfg.RateLimitBurst},
	}, handler)
	// Tracing is outermost so every request gets a span, and so the logging
	// middleware below it can log the real trace and span IDs.
	handler = middleware.LoggingMiddleware("pamawas-reporter", handler)
	handler = middleware.ErrorLoggingMiddleware("pamawas-reporter", handler)
	handler = middleware.TracingMiddleware("pamawas-reporter", handler)
	// Service-to-service auth. Applied after the loggers so a rejected request
	// is still logged, and it covers every /api/v1 route — those trigger
	// Discord/Telegram/email delivery and report generation, so an
	// unauthenticated caller inside the cluster could page people.
	handler = middleware.ServiceTokenAuth(cfg.ServiceToken, middleware.IsProbeOrMetricsPath)(handler)

	// Create server
	// Write timeout covers report generation and delivery initiation. The
	// reporter no longer waits for investigation completion (that is the
	// scheduler's follow-up responsibility), so this is a bounded write timeout
	// rather than an investigation deadline.
	writeTimeout := 2 * time.Minute

	srv := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: writeTimeout,
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh

		log.Info().Msg("Shutdown signal received, stopping server...")
		h.Reporter().Stop()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Error().Err(err).Msg("Server forced to shutdown")
		}
	}()

	log.Info().Str("port", cfg.Port).Msg("Starting server")
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal().Err(err).Msg("Server failed")
	}

	log.Info().Msg("Server stopped gracefully")
}

func registerMetricsRoutes(r *http.ServeMux, metricsHandler http.Handler) {
	r.Handle("/metrics", metricsHandler)
}

func initLogger(cfg config.Config) {
	level, err := zerolog.ParseLevel(cfg.LogLevel)
	if err != nil {
		level = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(level)

	// Match the structured JSON format used by the other pamawas services:
	// human-readable console output in development, structured JSON in
	// production.
	if cfg.Environment == "development" {
		log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339}).With().Timestamp().Logger()
	} else {
		log.Logger = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}
}
