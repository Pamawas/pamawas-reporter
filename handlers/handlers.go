package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	"github.com/Pamawas/pamawas-reporter/config"
	"github.com/Pamawas/pamawas-reporter/metrics"
	"github.com/Pamawas/pamawas-reporter/models"
	"github.com/Pamawas/pamawas-reporter/service"
)

// writeJSON encodes v as JSON to w, logging any error.
func writeJSON(w http.ResponseWriter, v interface{}) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Error().Err(err).Msg("failed to encode JSON response")
	}
}

// Handler holds dependencies for HTTP handlers
type Handler struct {
	reporter *service.Reporter
	cfg      config.Config
	metrics  *metrics.Metrics
	db       *sql.DB
}

// NewHandler creates a new handler with dependencies.
func NewHandler(db *sql.DB, cfg config.Config, m *metrics.Metrics) *Handler {
	reporterCfg := service.ReporterConfig{
		DatabaseURL:                      cfg.DatabaseURL,
		Port:                             cfg.Port,
		DiscordWebhookURL:                cfg.DiscordWebhookURL,
		TelegramBotToken:                 cfg.TelegramBotToken,
		TelegramChatID:                   cfg.TelegramChatID,
		TelegramAPIBaseURL:               cfg.TelegramAPIBaseURL,
		EmailSMTPHost:                    cfg.EmailSMTPHost,
		EmailSMTPPort:                    cfg.EmailSMTPPort,
		EmailUsername:                    cfg.EmailUsername,
		EmailPassword:                    cfg.EmailPassword,
		EmailFrom:                        cfg.EmailFrom,
		EmailTo:                          cfg.EmailTo,
		HighSeverityThreshold:            cfg.HighSeverityThreshold,
		HighSeverityInvestigationTimeout: cfg.HighSeverityInvestigationTimeout,
		PrometheusURL:                    cfg.PrometheusURL,
		AvailabilityMetric:               cfg.AvailabilityMetric,
		AvailabilitySampleInterval:       cfg.AvailabilitySampleInterval,
		ReportTemplate:                   cfg.ReportTemplate,
		ServiceToken:                     cfg.ServiceToken,
		InvestigatorURL:                  cfg.InvestigatorURL,
		SummaryTimeout:                   cfg.SummaryTimeout,
		CircuitBreakerFailureThreshold:   cfg.CircuitBreakerFailureThreshold,
		CircuitBreakerResetTimeout:       cfg.CircuitBreakerResetTimeout,
	}

	reporter := service.NewReporter(db, reporterCfg, m)

	return &Handler{
		reporter: reporter,
		cfg:      cfg,
		metrics:  m,
		db:       db,
	}
}

// HealthHandler handles health check requests
func (h *Handler) HealthHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("HealthHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Debug().Str("path", r.URL.Path).Msg("HealthHandler: received health check")
	if err := h.db.PingContext(r.Context()); err != nil {
		h.metrics.DBConnectionErrors.Inc()
		log.Error().Err(err).Msg("HealthHandler: database connection failed")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, models.HealthResponse{Status: "unhealthy", Error: fmt.Sprintf("Database connection failed: %v", err)})
		return
	}
	w.WriteHeader(http.StatusOK)
	writeJSON(w, models.HealthResponse{Status: "healthy", Timestamp: time.Now().UTC(), Version: "1.0.0"})
}

// ReadyHandler handles readiness check requests
func (h *Handler) ReadyHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("ReadyHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Debug().Str("path", r.URL.Path).Msg("ReadyHandler: received readiness check")
	if err := h.db.PingContext(r.Context()); err != nil {
		log.Error().Err(err).Msg("ReadyHandler: database not ready")
		w.WriteHeader(http.StatusServiceUnavailable)
		writeJSON(w, models.ReadyResponse{Status: "not ready", Error: fmt.Sprintf("Database not ready: %v", err)})
		return
	}
	w.WriteHeader(http.StatusOK)
	writeJSON(w, models.ReadyResponse{Status: "ready"})
}

// ReportHandler handles typed report requests from the scheduler.
func (h *Handler) ReportHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("ReportHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	log.Info().
		Str("request_id", r.Header.Get("X-Request-ID")).
		Str("path", r.URL.Path).
		Msg("ReportHandler: processing report request")

	var payload models.ReportPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).
			Str("request_id", payload.RequestID).
			Msg("ReportHandler: invalid request body")
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	// Input validation
	if payload.RequestID == "" {
		log.Error().Str("path", r.URL.Path).Msg("ReportHandler: missing request_id")
		http.Error(w, "request_id is required", http.StatusBadRequest)
		return
	}
	if payload.ReportType == "" {
		log.Error().Str("request_id", payload.RequestID).Msg("ReportHandler: missing report_type")
		http.Error(w, "report_type is required", http.StatusBadRequest)
		return
	}
	if payload.ReportType != "daily" && payload.ReportType != "high_severity" {
		log.Error().Str("request_id", payload.RequestID).
			Str("report_type", payload.ReportType).
			Msg("ReportHandler: invalid report_type")
		http.Error(w, "report_type must be 'daily' or 'high_severity'", http.StatusBadRequest)
		return
	}
	periodStart, err := time.Parse(time.RFC3339, payload.PeriodStart)
	if err != nil {
		log.Error().Err(err).Str("request_id", payload.RequestID).
			Str("period_start", payload.PeriodStart).
			Msg("ReportHandler: invalid period_start")
		http.Error(w, "period_start must be a valid RFC3339 timestamp", http.StatusBadRequest)
		return
	}
	periodEnd, err := time.Parse(time.RFC3339, payload.PeriodEnd)
	if err != nil {
		log.Error().Err(err).Str("request_id", payload.RequestID).
			Str("period_end", payload.PeriodEnd).
			Msg("ReportHandler: invalid period_end")
		http.Error(w, "period_end must be a valid RFC3339 timestamp", http.StatusBadRequest)
		return
	}
	if !periodEnd.After(periodStart) {
		log.Error().Str("request_id", payload.RequestID).
			Msg("ReportHandler: period_end must be after period_start")
		http.Error(w, "period_end must be after period_start", http.StatusBadRequest)
		return
	}
	if payload.ReportType == "high_severity" && len(payload.IncidentIDs) == 0 {
		log.Error().Str("request_id", payload.RequestID).Msg("ReportHandler: high_severity requires incident_ids")
		http.Error(w, "incident_ids is required for high_severity reports", http.StatusBadRequest)
		return
	}

	log.Debug().
		Str("request_id", payload.RequestID).
		Str("report_type", payload.ReportType).
		Msg("ReportHandler: decoded payload")

	resp, err := h.reporter.ProcessReportRequest(r.Context(), payload)
	if err != nil {
		log.Error().Err(err).
			Str("request_id", payload.RequestID).
			Str("report_type", payload.ReportType).
			Msg("ReportHandler: report generation failed")
		http.Error(w, fmt.Sprintf("Report generation failed: %v", err), http.StatusInternalServerError)
		return
	}

	log.Info().
		Str("report_id", resp.ReportID).
		Str("request_id", payload.RequestID).
		Str("status", resp.Status).
		Msg("ReportHandler: report generated successfully")

	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, resp)
}

// StatusHandler returns the current status of the reporter
func (h *Handler) StatusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("StatusHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Debug().Str("path", r.URL.Path).Msg("StatusHandler: requested")

	// Gather circuit breaker states per channel
	cbStates := make(map[string]interface{})
	for _, channel := range []string{"discord", "telegram", "email", "prometheus"} {
		cb := h.reporter.CircuitBreakerFor(channel)
		snap := cb.Snapshot()
		cbStates[channel] = map[string]interface{}{
			"state":    snap.State,
			"failures": snap.Failures,
		}
	}

	writeJSON(w, map[string]interface{}{
		"uptime":           time.Since(h.reporter.StartTime()).String(),
		"version":          "1.0.0",
		"circuit_breakers": cbStates,
	})
}

// MetricsHandler returns the Prometheus metrics handler
func (h *Handler) MetricsHandler() http.Handler {
	return promhttp.Handler()
}

// Reporter returns the reporter instance
func (h *Handler) Reporter() *service.Reporter {
	return h.reporter
}

// RetryStalledDeliveriesHandler recovers stalled delivery attempts and triggers
// a retry sweep. Used by the scheduler or an operator to recover from leaked
// leases.
func (h *Handler) RetryStalledDeliveriesHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("RetryStalledDeliveriesHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	count, err := h.reporter.RecoverStalledDeliveries(r.Context())
	if err != nil {
		log.Error().Err(err).Msg("RetryStalledDeliveriesHandler: failed to recover stalled deliveries")
		http.Error(w, fmt.Sprintf("Failed to recover stalled deliveries: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]interface{}{
		"recovered": count,
		"message":   "Stalled delivery attempts recovered",
	})
}

// IncidentFindingsHandler serves one incident's investigation findings.
//
//   - GET /api/v1/incidents/{id}/findings
//
// Investigations run for every incident regardless of severity, but the alert
// card and the morning digest can only carry a cause and one action. This is
// the full record on demand: every finding, the run it came from, and the same
// cause and action list the cards derived from it.
func (h *Handler) IncidentFindingsHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("IncidentFindingsHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	incidentID := r.PathValue("id")
	if incidentID == "" {
		http.Error(w, "incident id is required", http.StatusBadRequest)
		return
	}

	findings, err := h.reporter.LoadIncidentFindings(r.Context(), incidentID)
	if err != nil {
		if errors.Is(err, service.ErrIncidentNotFound) {
			http.Error(w, "Incident not found", http.StatusNotFound)
			return
		}
		log.Error().Err(err).Str("incident_id", incidentID).
			Msg("IncidentFindingsHandler: failed to load findings")
		http.Error(w, "Failed to load incident findings", http.StatusInternalServerError)
		return
	}

	writeJSON(w, findings)
}

// AlertResolvedHandler sends an "alert resolved" message for a resolved event.
// Only severities at or above the configured threshold produce a user-facing
// message; lower severities are skipped silently.
func (h *Handler) AlertResolvedHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("AlertResolvedHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload models.AlertPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).
			Msg("AlertResolvedHandler: invalid request body")
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	if err := validateAlertPayload(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).Msg("AlertResolvedHandler: invalid payload")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resp, err := h.reporter.SendResolveAlert(r.Context(), payload)
	if err != nil {
		log.Error().Err(err).
			Str("request_id", payload.RequestID).
			Str("dedup_key", payload.DedupKey).
			Msg("AlertResolvedHandler: resolved alert delivery failed")
		http.Error(w, fmt.Sprintf("Resolve notification failed: %v", err), http.StatusInternalServerError)
		return
	}

	log.Info().
		Str("request_id", payload.RequestID).
		Str("dedup_key", payload.DedupKey).
		Bool("sent", resp.Sent).
		Bool("skipped", resp.Skipped).
		Msg("AlertResolvedHandler: resolved alert processed")

	w.WriteHeader(http.StatusOK)
	writeJSON(w, resp)
}

// AlertHandler sends the immediate high-severity alert for a firing event.
// Ingest forwards the event here the moment it is persisted — event-driven, so
// the user is notified immediately rather than on the correlator's next cycle
// or the scheduler's next poll. One-shot per condition: repeats are skipped as
// already_notified, and severities below the threshold are skipped silently.
func (h *Handler) AlertHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("AlertHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload models.AlertPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).
			Msg("AlertHandler: invalid request body")
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	if err := validateAlertPayload(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).Msg("AlertHandler: invalid payload")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	resp, err := h.reporter.SendAlert(r.Context(), payload)
	if err != nil {
		log.Error().Err(err).
			Str("request_id", payload.RequestID).
			Str("dedup_key", payload.DedupKey).
			Msg("AlertHandler: alert delivery failed")
		http.Error(w, fmt.Sprintf("Alert delivery failed: %v", err), http.StatusInternalServerError)
		return
	}

	log.Info().
		Str("request_id", payload.RequestID).
		Str("dedup_key", payload.DedupKey).
		Bool("sent", resp.Sent).
		Bool("skipped", resp.Skipped).
		Str("reason", resp.Reason).
		Msg("AlertHandler: alert processed")

	w.WriteHeader(http.StatusOK)
	writeJSON(w, resp)
}

// VerifyReportHandler delivers a stale-incident verification outcome as a card.
//
// The scheduler sends this after the investigator completes verification of an
// incident that went silent past INCIDENT_STALE_AFTER. The verdict and evidence
// explain why the incident was closed (recovered) or kept open (still down).
// Service-token protected like every mutation endpoint.
func (h *Handler) VerifyReportHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		log.Error().Str("method", r.Method).Str("path", r.URL.Path).
			Msg("VerifyReportHandler: method not allowed")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var payload models.VerifyReportPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		log.Error().Err(err).Str("path", r.URL.Path).
			Msg("VerifyReportHandler: invalid request body")
		http.Error(w, fmt.Sprintf("Invalid request body: %v", err), http.StatusBadRequest)
		return
	}

	resp, err := h.reporter.SendVerifyReport(r.Context(), payload)
	if err != nil {
		log.Error().Err(err).
			Str("incident_id", payload.IncidentID).
			Str("verdict", payload.Verdict).
			Msg("VerifyReportHandler: delivery failed")
		http.Error(w, fmt.Sprintf("Verification report delivery failed: %v", err), http.StatusInternalServerError)
		return
	}

	log.Info().
		Str("incident_id", payload.IncidentID).
		Str("verdict", payload.Verdict).
		Bool("sent", resp.Sent).
		Msg("VerifyReportHandler: verification report processed")

	w.WriteHeader(http.StatusOK)
	writeJSON(w, resp)
}

// validateAlertPayload enforces the event-sourced alert contract. There is no
// incident at alert time, so an incident id is neither required nor accepted;
// the condition is identified by DedupKey instead.
func validateAlertPayload(payload *models.AlertPayload) error {
	if payload.Title == "" {
		return fmt.Errorf("title is required")
	}
	if payload.Severity == "" {
		return fmt.Errorf("severity is required")
	}
	if payload.DedupKey == "" {
		return fmt.Errorf("dedup_key is required")
	}
	return nil
}
