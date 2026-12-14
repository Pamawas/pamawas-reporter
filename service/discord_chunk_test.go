package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/Pamawas/pamawas-reporter/models"
	"github.com/stretchr/testify/require"
)

// TestSendToDiscordUsesEmbeds verifies reports are delivered as embeds: one
// summary card plus one bordered card per incident. Discord's proportional
// font makes ASCII text boxes impossible to align, so the box comes from an
// embed (colored left bar) instead of the text template.
//
// A daily report is ONE message. Webhooks cannot create threads, so anything
// split off as "detail" would land in the channel and recreate the wall of
// text the digest exists to avoid.
func TestDailyReportIsOneDigestMessage(t *testing.T) {
	var payloads []map[string]interface{}
	capture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_123"}`))
	}))
	defer capture.Close()

	incidentID := "inc_abc123"
	// A morning daily report covers the day that just ended, so the title must
	// name the day the data belongs to (PeriodStart), not the day of the run
	// (PeriodEnd), which is midnight of the following day.
	report := models.Report{
		ID: "test-id", ReportType: "daily", Timezone: "UTC",
		TemplateVersion: "pamawas-report-v2", GeneratedAt: time.Now(),
		PeriodStart: time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
		PeriodEnd:   time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC),
	}

	r, mock := newMockReporter(t, ReporterConfig{DiscordWebhookURL: capture.URL})
	mock.ExpectQuery("SELECT discord_payload FROM reports").WithArgs("test-id").
		WillReturnRows(sqlmock.NewRows([]string{"discord_payload"}).AddRow(nil))
	mock.ExpectQuery("SELECT ri.incident_id, ri.inclusion_reason").
		WithArgs("test-id").
		WillReturnRows(sqlmock.NewRows([]string{"incident_id", "inclusion_reason"}).
			AddRow(incidentID, models.InclusionReasonNewlyStarted))
	mock.ExpectQuery("SELECT id, title, status, started_at, resolved_at, severity, environment").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "title", "status", "started_at", "resolved_at",
			"severity", "environment", "affected_services",
			"correlation_policy", "correlation_version", "last_event_at",
			"alert_summary", "alert_description", "alert_value",
			"alert_source_url", "alert_silence_url", "alert_labels",
		}).AddRow(incidentID, "Monitoring Target Down", "open", time.Now(),
			nil, "critical", "production", "{last-labs}", "service_time_window", 1, time.Now(), "", "", "", "", "", nil))

	if err := r.sendToDiscord(context.Background(), report); err != nil {
		t.Fatalf("sendToDiscord failed: %v", err)
	}

	require.Len(t, payloads, 1, "a daily report is exactly one message")
	// thread_name is rejected with 400 by non-forum channels; it must never
	// be sent.
	require.NotContains(t, payloads[0], "thread_name")

	embeds, ok := payloads[0]["embeds"].([]interface{})
	require.True(t, ok, "payload must contain embeds")
	require.Len(t, embeds, 1, "the channel gets exactly one digest card")
	digest, _ := embeds[0].(map[string]interface{})
	require.Contains(t, digest["title"], "Daily Report")
	require.Contains(t, digest["title"], "2026-11-15", "title names the day the report covers")
	require.NotContains(t, digest["title"], "2026-11-16", "title must not name the following day")
	desc, _ := digest["description"].(string)
	require.Contains(t, desc, "Needs attention")
	require.Contains(t, desc, "Monitoring Target Down")
}

// TestDailyDigestGroupsRecoveredConditions verifies a busy night stays
// scannable: repeated occurrences of one condition collapse to a single line
// with a count, rather than one line each.
func TestDailyDigestGroupsRecoveredConditions(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	var recovered []models.Incident
	for i := 0; i < 12; i++ {
		started := base.Add(time.Duration(i) * 10 * time.Minute)
		recovered = append(recovered, models.Incident{
			ID: fmt.Sprintf("inc_%d", i), Title: "Monitoring Target Down", Status: "resolved",
			Severity: "critical", AffectedServices: []string{"last-labs"},
			StartedAt: started, ResolvedAt: started.Add(5 * time.Minute),
		})
	}

	var sb strings.Builder
	digestRecoveredSection(&sb, recovered)
	out := sb.String()

	require.Contains(t, out, "×12", "repeated occurrences must collapse to a count")
	require.Contains(t, out, "~5m0s each")
	require.Equal(t, 1, strings.Count(out, "Monitoring Target Down"),
		"the condition must appear once, not once per occurrence")
}

// TestHighSeverityReportIsOneTriageCard verifies the immediate-report path is
// untouched by the daily digest: a single incident still renders as ONE card in
// triage order (cause, actions, evidence).
func TestHighSeverityReportIsOneTriageCard(t *testing.T) {
	var payloads []map[string]interface{}
	capture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		payloads = append(payloads, body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1"}`))
	}))
	defer capture.Close()

	incidentID := "inc_abc123"
	report := models.Report{
		ID: "test-id", ReportType: "high_severity", Timezone: "UTC",
		TemplateVersion: "pamawas-report-v2", GeneratedAt: time.Now(),
	}

	r, mock := newMockReporter(t, ReporterConfig{DiscordWebhookURL: capture.URL})
	mock.ExpectQuery("SELECT discord_payload FROM reports").WithArgs("test-id").
		WillReturnRows(sqlmock.NewRows([]string{"discord_payload"}).AddRow(nil))
	mock.ExpectQuery("SELECT ri.incident_id, ri.inclusion_reason").
		WithArgs("test-id").
		WillReturnRows(sqlmock.NewRows([]string{"incident_id", "inclusion_reason"}).
			AddRow(incidentID, models.InclusionReasonHighSeverityImmediate))
	mock.ExpectQuery("SELECT id, title, status, started_at, resolved_at, severity, environment").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "title", "status", "started_at", "resolved_at",
			"severity", "environment", "affected_services",
			"correlation_policy", "correlation_version", "last_event_at",
			"alert_summary", "alert_description", "alert_value",
			"alert_source_url", "alert_silence_url", "alert_labels",
		}).AddRow(incidentID, "Monitoring Target Down", "open", time.Now(),
			nil, "critical", "production", "{last-labs}", "service_time_window", 1, time.Now(), "", "", "", "", "", nil))
	mock.ExpectQuery("SELECT incident_id, run_id").
		WithArgs("test-id").
		WillReturnRows(sqlmock.NewRows([]string{"incident_id", "run_id"}).
			AddRow(incidentID, "irun_1"))
	mock.ExpectQuery("FROM evidence e").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "incident_id", "run_id", "type", "content", "source", "source_detail",
			"confidence", "supports_evidence", "contradicts_evidence", "ordinal",
		}).AddRow("evd_1", incidentID, "irun_1", "fact", "CPU load spiked to 17",
			"prometheus", "node_load1", 0.95, "{}", "{}", 0))

	if err := r.sendToDiscord(context.Background(), report); err != nil {
		t.Fatalf("sendToDiscord failed: %v", err)
	}

	require.Len(t, payloads, 1, "a single-incident report is one message, no thread")
	embeds, ok := payloads[0]["embeds"].([]interface{})
	require.True(t, ok)
	require.Len(t, embeds, 1, "one incident means one card")

	card, _ := embeds[0].(map[string]interface{})
	require.Equal(t, float64(0xE74C3C), card["color"], "critical incident card must be red")
	desc, _ := card["description"].(string)
	require.Contains(t, desc, "What we know")
	require.Contains(t, desc, "CPU load spiked to 17")
	require.NotContains(t, desc, "Investigation unavailable")
	require.NotContains(t, desc, "Availability:")
}

// TestSendToDiscordRateLimitRetry verifies a Discord 429 with Retry-After is
// retried after the delay and eventually succeeds. Exercised at the transport
// level, which is where rate limiting lives, so the test does not need a
// database to render embeds first.
func TestSendToDiscordRateLimitRetry(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 2 {
			// First attempt: rate limited, with retry_after in header (seconds)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		// Second attempt: success
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	r := NewReporter(nil, ReporterConfig{
		DiscordWebhookURL:     server.URL,
		DiscordRateLimitDelay: 10 * time.Millisecond,
	}, testMetrics())

	err := r.sendDiscordChunkWithRetry(context.Background(), 0, []byte(`{"embeds":[]}`))
	require.Nil(t, err, "sendDiscordChunkWithRetry should succeed after rate-limit retry")
	require.GreaterOrEqual(t, attempts, 2, "expected at least 2 attempts (initial + retry)")
}

// TestDailyDigestGroupsOpenConditions verifies the needs-attention list stays
// readable when correlation opens several incidents for one flapping condition.
// A real report had ten identical "Monitoring Target Down · last-labs" lines.
func TestDailyDigestGroupsOpenConditions(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	var open []models.Incident
	for i := 0; i < 10; i++ {
		open = append(open, models.Incident{
			ID: fmt.Sprintf("inc_%d", i), Title: "Monitoring Target Down", Status: "open",
			Severity: "critical", AffectedServices: []string{"last-labs"},
			StartedAt: base.Add(-time.Hour),
		})
	}

	var sb strings.Builder
	digestOpenSection(&sb, open, nil)
	out := sb.String()

	require.Contains(t, out, "(×10, reopened)")
	require.Equal(t, 1, strings.Count(out, "Monitoring Target Down"),
		"the condition must appear once, not once per incident")
	require.Contains(t, out, "open since")
	require.Contains(t, out, "Cause unestablished")
	require.Contains(t, out, "Next check** · Inspect the source rule evaluation for last-labs")
}

// TestDailyDigestShowsCauseAndActionForOpenConditions pins what the morning
// digest gained. Investigations run for every incident regardless of severity,
// but the digest used to show only the condition and how long it had been open,
// so a reader had to open a second card to learn what was wrong.
//
// Recovered conditions stay terse: their cause is history, and one paragraph
// each would rebuild the wall of text the digest exists to replace.
func TestDailyDigestShowsCauseAndActionForOpenConditions(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	open := []models.Incident{{
		ID: "inc_open", Title: "Monitoring Target Down", Status: "open",
		Severity: "critical", AffectedServices: []string{"last-labs"}, StartedAt: base.Add(-time.Hour),
	}}
	evidence := map[string][]models.Evidence{
		"inc_open": {
			{Type: "likely_cause", Content: "netbird-agent tunnel dropped on last-labs", Confidence: 0.85},
			{Type: "recommendation", Content: "Restart netbird-agent and check relay connectivity", Confidence: 0.8},
			{Type: "fact", Content: "up metric dropped to 0 at 03:42 UTC", Confidence: 1.0},
		},
	}

	var sb strings.Builder
	digestOpenSection(&sb, open, evidence)
	out := sb.String()

	require.Contains(t, out, "netbird-agent tunnel dropped")
	require.Contains(t, out, "Restart netbird-agent")
	require.Contains(t, out, "up metric dropped to 0")
	require.Contains(t, out, "Next check")
}

// TestDailyDigestMarksAHypothesisAsUnconfirmed keeps the digest honest: an
// unconfirmed cause must not read like a conclusion in one line.
func TestDailyDigestMarksAHypothesisAsUnconfirmed(t *testing.T) {
	base := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	open := []models.Incident{{
		ID: "inc_h", Title: "RAM", Status: "open", Severity: "high",
		AffectedServices: []string{"koba-labs"}, StartedAt: base,
	}}
	evidence := map[string][]models.Evidence{
		"inc_h": {{Type: "hypothesis", Content: "possible memory pressure", Confidence: 0.3}},
	}

	var sb strings.Builder
	digestOpenSection(&sb, open, evidence)

	require.Contains(t, sb.String(), "💭")
	require.NotContains(t, sb.String(), "🎯")
}

func TestClipSentenceCutsAtWordBoundary(t *testing.T) {
	long := "The node ran out of memory because the wazuh container leaked heap steadily"
	got := clipSentence(long, 30)

	require.LessOrEqual(t, len([]rune(got)), 31, "clip must respect the limit: %q", got)
	require.True(t, strings.HasSuffix(got, "…"), "clipped text must show it was clipped: %q", got)
	require.NotContains(t, got, "  ", "no double spaces from the cut")

	short := clipSentence("short cause", 100)
	require.Equal(t, "short cause", short)
}

// TestDailyDigestOmitsAnAvailabilityLineItCannotCompute pins the fix for a line
// that could only ever read "Availability: unavailable".
//
// The only configured source is AVAILABILITY_METRIC=up, which is one series per
// scrape target — 125 in the live cluster — while the calculation requires
// exactly one series. The label carried no information and occupied the
// most-read line of the digest.
func TestDailyDigestOmitsAnAvailabilityLineItCannotCompute(t *testing.T) {
	r := &Reporter{config: ReporterConfig{AvailabilityMetric: "up"}}
	if line := r.availabilityLine(-1); line != "" {
		t.Fatalf("an uncomputable availability must render nothing, got %q", line)
	}
	if line := r.availabilityLine(99.95); !strings.Contains(line, "99.95%") {
		t.Fatalf("a computed availability must still render, got %q", line)
	}
}

// TestDailyDigestAgreesWithASingleOpenIncident pins the grammar of the line a
// reader sees first. The 2026-12-13 digest opened with "1 remain open".
func TestDailyDigestAgreesWithASingleOpenIncident(t *testing.T) {
	summary := deterministicDailySummary([]models.Incident{
		{ID: "a", Status: "open", Severity: "warning"},
		{ID: "b", Status: "resolved", Severity: "warning"},
	})
	require.Contains(t, summary, "1 remains open")
	require.NotContains(t, summary, "1 remain open")
}

// TestDailyDigestSortsRecoveredConditionsBySeverity pins the ordering a reader
// expects. The recovered list preserved input order, which buried criticals
// (Authentik Worker Absent, MySQL Replica I/O Thread Stopped) between warnings.
func TestDailyDigestSortsRecoveredConditionsBySeverity(t *testing.T) {
	now := time.Now()
	resolved := func(id, title, severity string, mins int) models.Incident {
		return models.Incident{
			ID: id, Title: title, Status: "resolved", Severity: severity,
			AffectedServices: []string{"target"},
			StartedAt:        now.Add(-time.Duration(mins) * time.Minute), ResolvedAt: now,
		}
	}
	var sb strings.Builder
	digestRecoveredSection(&sb, []models.Incident{
		resolved("w1", "Warning Thing", "warning", 60),
		resolved("c1", "Critical Thing", "critical", 5),
		resolved("i1", "Info Thing", "info", 1),
	})
	out := sb.String()
	critAt := strings.Index(out, "Critical Thing")
	warnAt := strings.Index(out, "Warning Thing")
	infoAt := strings.Index(out, "Info Thing")
	if critAt < 0 || warnAt < 0 || infoAt < 0 {
		t.Fatalf("all conditions must appear:\n%s", out)
	}
	if !(critAt < warnAt && warnAt < infoAt) {
		t.Fatalf("recovered conditions must be ordered by severity:\n%s", out)
	}
}

// TestDailyDigestCollapsesDatasourceErrors pins the treatment of alerts about
// the monitoring stack's own scrape failures. Two of them cost two of fifteen
// lines in the 2026-12-13 digest.
func TestDailyDigestCollapsesDatasourceErrors(t *testing.T) {
	now := time.Now()
	var sb strings.Builder
	digestRecoveredSection(&sb, []models.Incident{
		{ID: "d1", Title: "DatasourceError · Kubernetes Host Certificate Metrics Missing",
			Status: "resolved", Severity: "warning", StartedAt: now.Add(-time.Hour), ResolvedAt: now},
		{ID: "d2", Title: "DatasourceError · Kubernetes Host Certificate Expired",
			Status: "resolved", Severity: "critical", StartedAt: now.Add(-time.Hour), ResolvedAt: now},
		{ID: "r1", Title: "Real Problem", Status: "resolved", Severity: "warning",
			AffectedServices: []string{"svc"}, StartedAt: now.Add(-time.Minute), ResolvedAt: now},
	})
	out := sb.String()
	require.Contains(t, out, "Real Problem")
	require.Contains(t, out, "Datasource errors")
	require.Contains(t, out, "2 monitoring-stack scrape failures")
	require.NotContains(t, out, "Certificate Expired",
		"individual datasource failures must not each take a line")
}

// TestDailyDigestNamesTheDominantConditions pins the line that answers "what
// actually happened last night".
//
// A busy night is usually two chronic problems: in the 2026-12-13 digest,
// Proxmox Host High Memory and Ceph OSD High Latency were 22 of 52 incidents,
// discoverable only by counting bullets.
func TestDailyDigestNamesTheDominantConditions(t *testing.T) {
	now := time.Now()
	var incidents []models.Incident
	for i := 0; i < 11; i++ {
		incidents = append(incidents, models.Incident{
			ID: fmt.Sprintf("p%d", i), Title: "Proxmox Host High Memory", Status: "resolved",
			Severity: "warning", AffectedServices: []string{"proxmox"},
			StartedAt: now.Add(-time.Hour), ResolvedAt: now,
		})
	}
	for i := 0; i < 11; i++ {
		incidents = append(incidents, models.Incident{
			ID: fmt.Sprintf("c%d", i), Title: "Ceph OSD High Latency", Status: "resolved",
			Severity: "warning", AffectedServices: []string{"ceph"},
			StartedAt: now.Add(-time.Hour), ResolvedAt: now,
		})
	}
	for i := 0; i < 6; i++ {
		incidents = append(incidents, models.Incident{
			ID: fmt.Sprintf("o%d", i), Title: fmt.Sprintf("One Off %d", i), Status: "resolved",
			Severity: "warning", AffectedServices: []string{"x"},
			StartedAt: now.Add(-time.Minute), ResolvedAt: now,
		})
	}

	open, recovered := splitByStatus(incidents)
	line := digestPatternLine(open, recovered, nil)
	require.Contains(t, line, "Proxmox Host High Memory ×11")
	require.Contains(t, line, "Ceph OSD High Latency ×11")
	require.Contains(t, line, "22 of 28 incidents")
	require.NotContains(t, line, "One Off", "one-off conditions are not dominant")

	// An ordinary day is not given a sentence stating the obvious.
	small := []models.Incident{
		{ID: "a", Title: "A", Status: "resolved"},
		{ID: "b", Title: "B", Status: "resolved"},
	}
	require.Empty(t, digestPatternLine(nil, small, nil))
}

// TestDailyDigestGroupsLateRecoveries pins that the section which lost its
// grouping gets it back. Two separate Ceph OSD lines appeared for one condition.
func TestDailyDigestGroupsLateRecoveries(t *testing.T) {
	loc := time.UTC
	resolvedAt := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	var sb strings.Builder
	digestLateRecoveries(&sb, []models.Incident{
		{ID: "a", Title: "Ceph OSD High Latency", Status: "resolved", Severity: "warning",
			AffectedServices: []string{"ceph"}, ResolvedAt: resolvedAt},
		{ID: "b", Title: "Ceph OSD High Latency", Status: "resolved", Severity: "warning",
			AffectedServices: []string{"ceph"}, ResolvedAt: resolvedAt.Add(time.Hour)},
	}, loc)
	out := sb.String()
	require.Equal(t, 1, strings.Count(out, "Ceph OSD High Latency"),
		"one condition must not take two lines")
	require.Contains(t, out, "×2")
}
