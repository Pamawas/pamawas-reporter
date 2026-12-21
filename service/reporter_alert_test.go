package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"

	"github.com/Pamawas/pamawas-reporter/models"
)

// newAlertTestReporter wires a reporter against a fake Discord webhook so the
// delivery path is exercised end to end without real credentials.
func newAlertTestReporter(t *testing.T, threshold string) (*Reporter, sqlmock.Sqlmock, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Logf("failed to drain body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	r, mock := newMockReporter(t, ReporterConfig{
		DiscordWebhookURL:     server.URL,
		HighSeverityThreshold: threshold,
	})
	return r, mock, &calls
}

func TestSendAlertSkipsBelowThreshold(t *testing.T) {
	r, _, calls := newAlertTestReporter(t, "high")

	resp, err := r.SendAlert(context.Background(), models.AlertPayload{
		Title:       "Warning alert",
		Severity:    "warning",
		Environment: "production",
		DedupKey:    "grafana:warn1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Sent || !resp.Skipped || resp.Reason != "severity_below_threshold" {
		t.Fatalf("expected below-threshold skip, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("delivery attempted %d times for below-threshold severity", got)
	}
}

func TestSendAlertOneShotClaim(t *testing.T) {
	r, mock, calls := newAlertTestReporter(t, "high")

	// Alert details come from the event, so no incident lookup is needed.
	payload := models.AlertPayload{
		Title:       "Critical alert",
		Severity:    "critical",
		Environment: "production",
		StartedAt:   time.Now().Add(-time.Hour).Format(time.RFC3339),
		DedupKey:    "grafana:abc123",
	}

	// First fire claims the condition.
	mock.ExpectQuery("INSERT INTO idempotency_records").
		WillReturnRows(sqlmock.NewRows([]string{"key_hash"}).AddRow("hash"))

	resp, err := r.SendAlert(context.Background(), payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Sent {
		t.Fatalf("expected alert sent, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("expected exactly 1 delivery, got %d", got)
	}

	// A Grafana re-fire finds the claim already taken.
	mock.ExpectQuery("INSERT INTO idempotency_records").
		WillReturnError(sql.ErrNoRows)

	resp, err = r.SendAlert(context.Background(), payload)
	if err != nil {
		t.Fatalf("unexpected error on re-fire: %v", err)
	}
	if resp.Sent || !resp.Skipped || resp.Reason != "already_notified" {
		t.Fatalf("expected already_notified skip, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("re-fire produced a duplicate delivery (calls=%d)", got)
	}
}

func TestSendResolveAlertGatesOnSameThreshold(t *testing.T) {
	r, _, calls := newAlertTestReporter(t, "high")

	resp, err := r.SendResolveAlert(context.Background(), models.AlertPayload{
		Title:       "Warning alert",
		Severity:    "warning",
		Environment: "production",
		DedupKey:    "grafana:warn1",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Sent || !resp.Skipped || resp.Reason != "severity_below_threshold" {
		t.Fatalf("expected resolve skip on low severity, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("resolve delivery attempted %d times for below-threshold severity", got)
	}
}

// TestAlertPathsUseEmbeds verifies both the firing alert and the resolved
// alert render as bordered embeds, not plain text, and carry the right bar
// color (severity-colored when firing, green once resolved).
func TestAlertPathsUseEmbeds(t *testing.T) {
	var payloads []map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		payloads = append(payloads, p)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	r, mock := newMockReporter(t, ReporterConfig{
		DiscordWebhookURL:     server.URL,
		HighSeverityThreshold: "high",
	})

	payload := models.AlertPayload{
		Title:       "Monitoring Target Down",
		Severity:    "critical",
		Environment: "production",
		StartedAt:   time.Now().Add(-time.Hour).Format(time.RFC3339),
		DedupKey:    "grafana:down1",
	}

	// Firing alert: claim succeeds, then delivers.
	mock.ExpectQuery("INSERT INTO idempotency_records").
		WillReturnRows(sqlmock.NewRows([]string{"key_hash"}).AddRow("hash"))
	resp, err := r.SendAlert(context.Background(), payload)
	if err != nil || !resp.Sent {
		t.Fatalf("alert failed: resp=%+v err=%v", resp, err)
	}

	// Resolved alert: releases the claim, then delivers.
	mock.ExpectExec("DELETE FROM idempotency_records").
		WillReturnResult(sqlmock.NewResult(0, 1))
	resp, err = r.SendResolveAlert(context.Background(), payload)
	if err != nil || !resp.Sent {
		t.Fatalf("resolved alert failed: resp=%+v err=%v", resp, err)
	}

	if len(payloads) != 2 {
		t.Fatalf("expected 2 webhook calls, got %d", len(payloads))
	}
	for i, p := range payloads {
		if _, hasContent := p["content"]; hasContent {
			t.Errorf("payload %d used plain content instead of embeds", i)
		}
		embeds, ok := p["embeds"].([]interface{})
		if !ok || len(embeds) != 1 {
			t.Fatalf("payload %d: expected exactly 1 embed, got %#v", i, p["embeds"])
		}
		embed := embeds[0].(map[string]interface{})
		if i == 0 {
			if embed["color"] != float64(0xE74C3C) {
				t.Errorf("firing alert bar should be critical red, got %v", embed["color"])
			}
			if !strings.Contains(embed["title"].(string), "🚨") {
				t.Errorf("firing alert title should carry the alarm marker: %v", embed["title"])
			}
		} else {
			if embed["color"] != float64(0x2ECC71) {
				t.Errorf("resolved alert bar should be green, got %v", embed["color"])
			}
			if !strings.Contains(embed["title"].(string), "✅") {
				t.Errorf("resolved alert title should carry the check marker: %v", embed["title"])
			}
		}
	}
}

// TestAlertNamesTheTargetNotTheSender is the regression test for ambiguous
// alerts: a Grafana alert names no service, and ingest used to fill the gap
// with the literal "grafana" — the sender — so every card read
// "Services: grafana" and never said what was actually down. The card must
// name the target (Grafana's `instance`) and the job instead.
func TestAlertNamesTheTargetNotTheSender(t *testing.T) {
	var payloads []map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		payloads = append(payloads, p)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	r, mock := newMockReporter(t, ReporterConfig{
		DiscordWebhookURL:     server.URL,
		HighSeverityThreshold: "high",
	})

	payload := models.AlertPayload{
		Title:       "Monitoring Target Down",
		Severity:    "critical",
		Environment: "production",
		Target:      "last-labs",
		Job:         "docker_cadvisor",
		StartedAt:   time.Now().Add(-time.Minute).Format(time.RFC3339),
		DedupKey:    "grafana:24188862b3fad691",
	}

	mock.ExpectQuery("INSERT INTO idempotency_records").
		WillReturnRows(sqlmock.NewRows([]string{"key_hash"}).AddRow("hash"))
	if _, err := r.SendAlert(context.Background(), payload); err != nil {
		t.Fatalf("alert failed: %v", err)
	}

	if len(payloads) != 1 {
		t.Fatalf("expected 1 webhook call, got %d", len(payloads))
	}
	embeds, ok := payloads[0]["embeds"].([]interface{})
	if !ok || len(embeds) != 1 {
		t.Fatalf("expected exactly 1 embed, got %#v", payloads[0]["embeds"])
	}
	embed, ok := embeds[0].(map[string]interface{})
	if !ok {
		t.Fatalf("embed is not an object: %#v", embeds[0])
	}

	got := map[string]string{}
	fields, ok := embed["fields"].([]interface{})
	if !ok {
		t.Fatalf("embed has no fields: %#v", embed)
	}
	for _, f := range fields {
		field, ok := f.(map[string]interface{})
		if !ok {
			continue
		}
		name, hasName := field["name"].(string)
		value, hasValue := field["value"].(string)
		if hasName && hasValue {
			got[name] = value
		}
	}

	if got["Target"] != "last-labs" {
		t.Errorf("card must name the target, got %q (fields: %v)", got["Target"], got)
	}
	// Escaped: `docker_cadvisor` carries one underscore, which Discord reads as
	// an italic delimiter and consumes.
	if got["Job"] != `docker\_cadvisor` {
		t.Errorf("card must name the scrape job, got %q", got["Job"])
	}
	if _, hasServices := got["Services"]; hasServices {
		t.Errorf("card must not repeat a derived service, got %q", got["Services"])
	}
}

// TestFindingsCiteTheirSourceAndSeparateActions verifies the card answers two
// questions a reader asks about every finding: where did this come from
// (metrics, logs, inference) and what should I do about it. Recommendations are
// rendered as actions, not mixed into the evidence as more claims.
func TestFindingsCiteTheirSourceAndSeparateActions(t *testing.T) {
	evList := []models.Evidence{
		{Type: "fact", Content: "node_load1 hit 16.37", Source: "prometheus",
			SourceDetail: `node_load1{instance="koba-labs"}`, Confidence: 0.95},
		{Type: "fact", Content: "netbird-agent logged stream disconnects", Source: "loki",
			SourceDetail: "kubernetes_container_name=netbird-agent", Confidence: 0.95},
		{Type: "likely_cause", Content: "netbird-agent reconnects caused the load", Source: "llm",
			Confidence: 0.85},
		{Type: "recommendation", Content: "Pin netbird-agent to a stable relay", Source: "llm",
			Confidence: 0.8},
	}

	out := formatIncidentFindings(models.Incident{}, evList)

	// Underscores are escaped: Discord treats a bare one as an italic
	// delimiter, which deletes the character and italicises the rest of the
	// line. `node_load1` reached the reader as "node" followed by italic "load1".
	if !strings.Contains(out, `_[Prometheus]_`) {
		t.Errorf("metric finding must identify Prometheus, got:\n%s", out)
	}
	if !strings.Contains(out, `_[Loki]_`) {
		t.Errorf("log finding must identify Loki, got:\n%s", out)
	}
	if strings.Contains(out, `{instance=`) || strings.Contains(out, "kubernetes\\_container\\_name=") {
		t.Errorf("audit selectors must not appear in reader-facing evidence:\n%s", out)
	}
	if !strings.Contains(out, "_[inferred]_") {
		t.Errorf("synthesized finding must be marked as inference, got:\n%s", out)
	}
	if !strings.Contains(out, "**Next check**") {
		t.Errorf("recommendations must have their own section, got:\n%s", out)
	}
	if !strings.Contains(out, "Pin netbird-agent to a stable relay") {
		t.Errorf("recommendation text missing, got:\n%s", out)
	}
	// The action must not appear as an evidence line as well.
	if strings.Contains(out, "**RECOMMENDATION**") {
		t.Errorf("recommendation leaked into the findings list:\n%s", out)
	}
}

// TestTriageOrderPutsTheAnswerFirst pins the reading order of a single-incident
// card. An on-call engineer opens this while something is broken: the likely
// cause and the actions come before the supporting evidence, and the
// highest-confidence cause is the one surfaced.
func TestTriageOrderPutsTheAnswerFirst(t *testing.T) {
	evList := []models.Evidence{
		{ID: "e1", Type: "fact", Content: "pod restarted", Source: "loki", Confidence: 0.9},
		{ID: "e2", Type: "likely_cause", Content: "rolling deployment replaced the pod", Source: "llm", Confidence: 0.95},
		{ID: "e3", Type: "likely_cause", Content: "weaker theory", Source: "llm", Confidence: 0.55},
		{ID: "e4", Type: "recommendation", Content: "Verify the new pod is serving", Source: "llm", Confidence: 0.8},
	}

	cause, actions, evidence := triageFindings(evList)

	if cause == nil || cause.ID != "e2" {
		t.Fatalf("expected the highest-confidence likely cause (e2), got %+v", cause)
	}
	if len(actions) != 1 || actions[0].ID != "e4" {
		t.Fatalf("expected the recommendation to be split out, got %+v", actions)
	}
	// The surfaced cause must not be repeated in the evidence list, and the
	// weaker cause must still be shown.
	if len(evidence) != 2 {
		t.Fatalf("expected 2 supporting items, got %d: %+v", len(evidence), evidence)
	}
	for _, ev := range evidence {
		if ev.ID == "e2" {
			t.Error("surfaced cause was duplicated in supporting evidence")
		}
	}
}

func TestSingleIncidentCardReadsObservationThenCauseThenAction(t *testing.T) {
	evList := []models.Evidence{
		{ID: "e1", Type: "fact", Content: "FACT BODY", Source: "loki", Confidence: 0.9},
		{ID: "e2", Type: "likely_cause", Content: "CAUSE BODY", Source: "llm", Confidence: 0.95},
		{ID: "e4", Type: "recommendation", Content: "ACTION BODY", Source: "llm", Confidence: 0.8},
	}

	embed := buildSingleIncidentEmbedForTest(models.Incident{
		ID: "inc_1", Title: "Monitoring Target Down", Status: "open", Severity: "critical",
		StartedAt: time.Now().Add(-time.Hour),
	}, evList)

	desc := embed.Description
	causeAt := strings.Index(desc, "Likely cause")
	actionAt := strings.Index(desc, "Next check")
	observationAt := strings.Index(desc, "What we know")
	if causeAt < 0 || actionAt < 0 || observationAt < 0 {
		t.Fatalf("missing a section; got:\n%s", desc)
	}
	if !(observationAt < causeAt && causeAt < actionAt) {
		t.Fatalf("sections out of triage order:\n%s", desc)
	}
}

// buildSingleIncidentEmbedForTest adapts the method for tests that do not need
// a database-backed reporter.
func TestPartialInvestigationCardShowsCauseAssessmentAndActions(t *testing.T) {
	embed := buildSingleIncidentEmbedForTest(models.Incident{
		ID: "inc_partial", Title: "CPU", Status: "resolved", Severity: "warning",
		StartedAt: time.Now().Add(-time.Hour),
	}, []models.Evidence{
		{ID: "fact", Type: "fact", Content: "CPU rate increased", Source: "prometheus", Confidence: 1},
		{ID: "cause", Type: "unknown", Content: "Root cause is unconfirmed.", Source: "system", SourceDetail: "causal-verdict enforcement"},
		{ID: "action", Type: "recommendation", Content: "Inspect the changing workload", Source: "system", Confidence: 1},
	})
	causeAt := strings.Index(embed.Description, "Cause not established")
	actionAt := strings.Index(embed.Description, "Next check")
	observationAt := strings.Index(embed.Description, "What we know")
	if observationAt < 0 || causeAt <= observationAt || actionAt <= causeAt {
		t.Fatalf("missing or misplaced partial-report sections: %s", embed.Description)
	}
	if strings.Contains(embed.Description, "Likely cause") {
		t.Fatal("unconfirmed root cause must not be presented as likely")
	}
}

func TestSourceGapIsNotRenderedAsSupportingEvidence(t *testing.T) {
	embed := buildSingleIncidentEmbedForTest(models.Incident{
		ID: "inc_gap", Title: "Ceph OSD High Latency", Status: "resolved",
		Severity: "warning", StartedAt: time.Now().Add(-time.Minute),
	}, []models.Evidence{
		{ID: "fact", Type: "fact", Content: "OSD latency peaked at 271 ms", Source: "prometheus"},
		{ID: "cause", Type: "hypothesis", Content: "Storage contention is plausible", Source: "llm", Confidence: 0.35},
		{ID: "gap", Type: "unknown", Content: "Loki has no matching Ceph target", Source: "system"},
		{ID: "action", Type: "recommendation", Content: "Compare disk queue depth", Source: "system"},
	})

	supportAt := strings.Index(embed.Description, "What we know")
	gapAt := strings.Index(embed.Description, "Evidence gap")
	if supportAt < 0 || gapAt <= supportAt {
		t.Fatalf("supporting evidence and gaps must be separate sections: %s", embed.Description)
	}
	supportingSection := embed.Description[supportAt:gapAt]
	if strings.Contains(supportingSection, "Loki has no matching Ceph target") {
		t.Fatalf("a source gap was presented as supporting evidence: %s", embed.Description)
	}
	if !strings.Contains(embed.Description[gapAt:], "Loki has no matching Ceph target") {
		t.Fatalf("source gap missing from evidence-gaps section: %s", embed.Description)
	}
}

func buildSingleIncidentEmbedForTest(inc models.Incident, evList []models.Evidence) discordEmbed {
	r := &Reporter{config: ReporterConfig{HighSeverityThreshold: "high"}}
	report := models.Report{TemplateVersion: "pamawas-report-v2", GeneratedAt: time.Now()}
	return r.buildSingleIncidentEmbed(report, inc, evList, models.InclusionReasonHighSeverityImmediate)
}

// TestRepeatedResolveNotifiesOnce is the regression test for duplicate
// "alert resolved" cards. Grafana re-sends `resolved` every evaluation
// interval, exactly as it re-sends `firing`. The resolve consumes the firing
// claim, so the first one notifies and every repeat finds nothing outstanding.
func TestRepeatedResolveNotifiesOnce(t *testing.T) {
	r, mock, calls := newAlertTestReporter(t, "high")

	payload := models.AlertPayload{
		Title:       "Monitoring Target Down",
		Severity:    "critical",
		Environment: "production",
		Target:      "last-labs",
		Job:         "docker_cadvisor",
		StartedAt:   time.Now().Add(-5 * time.Minute).Format(time.RFC3339),
		DedupKey:    "grafana:24188862b3fad691",
	}

	// The firing alert's claim is still outstanding: this resolve owns it.
	mock.ExpectExec("DELETE FROM idempotency_records").
		WillReturnResult(sqlmock.NewResult(0, 1))

	resp, err := r.SendResolveAlert(context.Background(), payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.Sent {
		t.Fatalf("expected the recovery to be announced, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("expected 1 delivery, got %d", got)
	}

	// Grafana repeats the resolved notification; the claim is already consumed.
	mock.ExpectExec("DELETE FROM idempotency_records").
		WillReturnResult(sqlmock.NewResult(0, 0))

	resp, err = r.SendResolveAlert(context.Background(), payload)
	if err != nil {
		t.Fatalf("unexpected error on repeat: %v", err)
	}
	if resp.Sent || !resp.Skipped || resp.Reason != "no_outstanding_alert" {
		t.Fatalf("expected no_outstanding_alert skip, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("repeat resolve produced a duplicate card (calls=%d)", got)
	}
}

// TestResolvedCardFoldsDowntimeIntoTheSummary verifies the card keeps a clean
// three-column grid: Downtime as a seventh field wrapped alone onto its own row.
func TestResolvedCardFoldsDowntimeIntoTheSummary(t *testing.T) {
	started := time.Date(2026, 11, 15, 13, 37, 20, 0, time.UTC)
	embed := buildResolvedAlertEmbed(alertSubject{
		Title: "Monitoring Target Down", Severity: "critical",
		Environment: "production", Target: "last-labs", Job: "docker_cadvisor",
		StartedAt: started,
	}, started.Add(5*time.Minute+34*time.Second), "inc_abc123")

	if !strings.Contains(embed.Description, "5m34s") {
		t.Errorf("downtime must be stated in the summary, got %q", embed.Description)
	}
	if strings.Contains(embed.Description, "no longer firing") {
		t.Errorf("description repeats the title and Resolved field: %q", embed.Description)
	}
	for _, f := range embed.Fields {
		if f.Name == "Downtime" {
			t.Error("downtime must not be a field; it wraps alone onto its own row")
		}
	}
	if embed.Title != "✅ Resolved • Monitoring Target Down • last-labs" {
		t.Errorf("expected title with target, got %q", embed.Title)
	}
	// 5 identity fields + Resolved = two full rows of three.
	if len(embed.Fields) != 6 {
		t.Errorf("expected 6 fields for a clean grid, got %d: %+v", len(embed.Fields), embed.Fields)
	}
}

// TestFiringCardStatesFiringDuration verifies the card carries the urgency
// signal an on-call reader needs: a 30-second blip and a 40-minute outage read
// identically from a start timestamp alone.
func TestFiringCardStatesFiringDuration(t *testing.T) {
	embed := buildAlertEmbed(alertSubject{
		Title: "Monitoring Target Down", Severity: "critical", Environment: "production",
		Target: "last-labs", Job: "docker_cadvisor",
		StartedAt: time.Now().Add(-12 * time.Minute),
	})

	if embed.Title != "🚨 Firing • Monitoring Target Down • last-labs" {
		t.Errorf("expected title with target, got %q", embed.Title)
	}

	var firingFor string
	for _, f := range embed.Fields {
		if f.Name == "Firing for" {
			firingFor = f.Value
		}
	}
	if !strings.HasPrefix(firingFor, "12m") {
		t.Errorf("expected a firing duration near 12m, got %q", firingFor)
	}
	// Six inline fields fill two rows of three; the duration must not dangle
	// alone on a third row.
	if len(embed.Fields)%3 != 0 {
		t.Errorf("expected a full grid of inline fields, got %d", len(embed.Fields))
	}
}

// TestRecurrenceCountsPriorOccurrences verifies the counting rule: prior only,
// within 24h, for the same environment + affected entity + alert name. Counting
// from `started_at < this alert's start` is what makes it correct on both the
// firing path (no incident exists yet) and the resolved path (the current
// incident started exactly then, so it is excluded).
func TestRecurrenceCountsPriorOccurrences(t *testing.T) {
	r, mock := newMockReporter(t, ReporterConfig{HighSeverityThreshold: "high"})
	started := time.Date(2026, 11, 15, 13, 37, 20, 0, time.UTC)
	subject := alertSubject{
		Title: "Monitoring Target Down", Environment: "production",
		Target: "last-labs", StartedAt: started,
	}

	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM incidents").
		WithArgs("production", "last-labs", "Monitoring Target Down", started).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))

	if got := r.countPriorOccurrences(context.Background(), subject); got != 3 {
		t.Fatalf("expected 3 prior occurrences, got %d", got)
	}
}

func TestRecurrenceSkipsWithoutAnIdentity(t *testing.T) {
	r, _ := newMockReporter(t, ReporterConfig{HighSeverityThreshold: "high"})
	// No target and no service: there is nothing to count, and the query must
	// not run at all (no sqlmock expectation is set).
	if got := r.countPriorOccurrences(context.Background(), alertSubject{
		Title: "Kube Job Failed", Environment: "production", StartedAt: time.Now(),
	}); got != 0 {
		t.Fatalf("expected no count without an affected entity, got %d", got)
	}
}

// TestRecurrenceRendersOnBothCards verifies the count reaches the reader on the
// firing page and on the recovery, and that a first occurrence stays quiet.
func TestRecurrenceRendersOnBothCards(t *testing.T) {
	started := time.Now().Add(-3 * time.Minute)
	base := alertSubject{
		Title: "Monitoring Target Down", Severity: "critical",
		Environment: "production", Target: "last-labs", Job: "docker_cadvisor",
		StartedAt: started, AlertKey: "grafana:abc",
	}

	first := buildAlertEmbed(base)
	if strings.Contains(first.Description, "occurrence") {
		t.Errorf("a first occurrence should not be labelled as recurring: %q", first.Description)
	}

	base.PriorOccurrences = 3
	recurring := buildAlertEmbed(base)
	if !strings.Contains(recurring.Description, "4th occurrence") {
		t.Errorf("expected '4th occurrence', got %q", recurring.Description)
	}

	resolved := buildResolvedAlertEmbed(base, started.Add(5*time.Minute), "inc_1")
	if !strings.Contains(resolved.Description, "4th occurrence") {
		t.Errorf("recovery must carry the recurrence too, got %q", resolved.Description)
	}
}

func TestOrdinal(t *testing.T) {
	cases := map[int]string{
		1: "1st", 2: "2nd", 3: "3rd", 4: "4th",
		11: "11th", 12: "12th", 13: "13th",
		21: "21st", 22: "22nd", 23: "23rd", 24: "24th", 101: "101st",
	}
	for in, want := range cases {
		if got := ordinal(in); got != want {
			t.Errorf("ordinal(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestReportCardsNameTheirReport pins provenance in the title.
//
// A bare "✅ RAM" card was indistinguishable from an immediate alert card, so a
// daily report containing a `warning` incident read like a warning alert that
// had bypassed HIGH_SEVERITY_THRESHOLD. The gate was working: those cards come
// from the scheduled report, which covers every incident regardless of
// severity. The title now says which it is.
func TestReportCardsNameTheirReport(t *testing.T) {
	inc := models.Incident{
		ID: "inc_1", Title: "CPU", Status: "resolved", Severity: "warning",
		Environment: "production", AffectedServices: []string{"kube-2"},
		StartedAt: time.Now().Add(-5 * time.Minute), ResolvedAt: time.Now(),
	}

	daily := buildIncidentEmbed(models.Report{ReportType: "daily", Timezone: "UTC"}, inc, nil, "newly_started")
	if !strings.HasPrefix(daily.Title, "📅 Daily Report") {
		t.Errorf("daily card must name the daily report, got %q", daily.Title)
	}
	if !strings.Contains(daily.Title, "CPU") {
		t.Errorf("title must still identify the incident, got %q", daily.Title)
	}

	high := buildIncidentEmbed(models.Report{ReportType: "high_severity", Timezone: "UTC"}, inc, nil, "newly_started")
	// An immediate card leads with the condition. Every immediate card is an
	// incident report, so the prefix distinguished nothing across the stored
	// corpus; the message-level summary card already names the report.
	if strings.HasPrefix(high.Title, "🚨 Incident Report") {
		t.Errorf("immediate card should lead with the condition, got %q", high.Title)
	}
	if !strings.HasPrefix(high.Title, "CPU") {
		t.Errorf("immediate card title must lead with the condition, got %q", high.Title)
	}
}

// TestSummarizeDayCallsTheInvestigator verifies the reporter asks the
// investigator for the prose summary. All LLM access lives there; the reporter
// holds no model credentials.
func TestSummarizeDayCallsTheInvestigator(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"summary":"One target briefly down; all recovered."}`))
	}))
	defer server.Close()

	r, _ := newMockReporter(t, ReporterConfig{
		InvestigatorURL:       server.URL,
		SummaryTimeout:        2 * time.Second,
		HighSeverityThreshold: "high",
	})

	summary := r.summarizeDay(context.Background(), models.Report{
		PeriodStart: time.Now().Add(-24 * time.Hour), PeriodEnd: time.Now(), Timezone: "UTC",
	}, []models.Incident{{Title: "RAM", Severity: "warning", Status: "resolved",
		AffectedServices: []string{"koba-labs"}, StartedAt: time.Now().Add(-time.Hour),
		ResolvedAt: time.Now()}})

	if gotPath != "/api/v1/summaries" {
		t.Errorf("expected the investigator summary endpoint, got %q", gotPath)
	}
	if summary != "One target briefly down; all recovered." {
		t.Errorf("unexpected summary %q", summary)
	}
}

// TestSummarizeDayDegradesQuietly verifies the digest never depends on the
// summary: an unreachable or failing investigator yields "", and the report
// still goes out with its deterministic lists.
func TestSummarizeDayDegradesQuietly(t *testing.T) {
	incidents := []models.Incident{{Title: "RAM", Severity: "warning", Status: "resolved"}}
	report := models.Report{Timezone: "UTC"}

	// Not configured at all.
	r, _ := newMockReporter(t, ReporterConfig{HighSeverityThreshold: "high"})
	if got := r.summarizeDay(context.Background(), report, incidents); got != "" {
		t.Errorf("expected no summary when unconfigured, got %q", got)
	}

	// Configured but unreachable.
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()
	r2, _ := newMockReporter(t, ReporterConfig{
		InvestigatorURL: failing.URL, SummaryTimeout: 2 * time.Second,
	})
	if got := r2.summarizeDay(context.Background(), report, incidents); got != "" {
		t.Errorf("expected no summary on a 5xx, got %q", got)
	}

	// No incidents: nothing to summarise, and no call should be made.
	r3, _ := newMockReporter(t, ReporterConfig{InvestigatorURL: failing.URL})
	if got := r3.summarizeDay(context.Background(), report, nil); got != "" {
		t.Errorf("expected no summary without incidents, got %q", got)
	}
}

// TestHypothesisIsNotPresentedAsLikelyCause pins the honesty of the top line.
// A hypothesis is the investigator admitting it did not converge; showing it
// under "Likely cause" with no qualifier tells a paged engineer the opposite
// of what the evidence supports.
func TestHypothesisIsNotPresentedAsLikelyCause(t *testing.T) {
	inc := models.Incident{
		ID: "inc_1", Title: "Monitoring Target Down", Status: "open", Severity: "critical",
		Environment: "production", AffectedServices: []string{"last-labs"},
		StartedAt: time.Now().Add(-10 * time.Minute),
	}
	r := &Reporter{}

	hypothesisCard := r.buildSingleIncidentEmbed(
		models.Report{ReportType: "high_severity", Timezone: "UTC"},
		inc,
		[]models.Evidence{{Type: "hypothesis", Content: "The node may be overloaded.", Confidence: 0.3}},
		"newly_started",
	)
	if strings.Contains(hypothesisCard.Description, "Likely cause") {
		t.Errorf("a hypothesis must not be labelled a likely cause:\n%s", hypothesisCard.Description)
	}
	if !strings.Contains(hypothesisCard.Description, "Possible cause") {
		t.Errorf("hypothesis card should say possible cause:\n%s", hypothesisCard.Description)
	}
	if !strings.Contains(hypothesisCard.Description, "30%") {
		t.Errorf("hypothesis card should state its confidence:\n%s", hypothesisCard.Description)
	}

	factCard := r.buildSingleIncidentEmbed(
		models.Report{ReportType: "high_severity", Timezone: "UTC"},
		inc,
		[]models.Evidence{{Type: "likely_cause", Content: "The node ran out of memory.", Confidence: 0.9}},
		"newly_started",
	)
	if !strings.Contains(factCard.Description, "Likely cause") {
		t.Errorf("a likely_cause should keep its label:\n%s", factCard.Description)
	}
}

// TestEvidenceUnderscoresAreEscaped pins the rendering bug a reader spotted in
// a delivered card: "_[incident history: get_related_incidents(...)]" showed a
// literal leading underscore, and "docker_cluster" arrived as "dockercluster".
//
// Discord uses a single underscore as its italic delimiter. In machine text —
// metric names, LogQL selectors, tool names — every one of them silently
// disappeared and toggled italics for the remainder of the line.
func TestEvidenceUnderscoresAreEscaped(t *testing.T) {
	ev := models.Evidence{
		Type:         "fact",
		Content:      "All targets on instance last-labs dropped to up=0",
		Source:       "incidents",
		SourceDetail: "get_related_incidents(service='last-labs', symptom_keywords=['Monitoring Target Down'])",
		Confidence:   1.0,
	}

	out := formatIncidentFindings(models.Incident{}, []models.Evidence{ev})

	if strings.Contains(out, "symptom_keywords") {
		t.Errorf("an unescaped underscore survived and would be eaten by Discord:\n%s", out)
	}
	if strings.Contains(out, `symptom\_keywords`) {
		t.Errorf("audit tool arguments must not be printed in report prose:\n%s", out)
	}
	// The italic marker this package emits must survive so the suffix still
	// renders as a citation rather than as literal punctuation.
	if !strings.Contains(out, " _[incident history]_\n") {
		t.Errorf("source citation must keep its italic markers:\n%s", out)
	}
}

func TestEvidenceSourceSuffixLabelsAlertPayload(t *testing.T) {
	ev := models.Evidence{Source: "alert", SourceDetail: "alert events: evt_1"}

	if got := evidenceSourceSuffix(ev); got != " _[alert payload]_" {
		t.Fatalf("unexpected alert source suffix: %q", got)
	}
}

// TestSingleIncidentCardLeadsWithWhatIsDown pins the reading order an on-call
// engineer asked for: what is broken, then the findings.
//
// Discord renders the description above the embed's fields, so the incident
// identity has to lead the description. Putting it in fields alone placed
// "Affected: last-labs" below a paragraph of analysis.
func TestSingleIncidentCardLeadsWithWhatIsDown(t *testing.T) {
	started := time.Now().Add(-52 * time.Minute)
	inc := models.Incident{
		ID: "inc_1", Title: "Monitoring Target Down", Status: "open", Severity: "critical",
		Environment: "production", AffectedServices: []string{"last-labs"}, StartedAt: started,
	}
	r := &Reporter{}

	card := r.buildSingleIncidentEmbed(
		models.Report{ReportType: "high_severity", Timezone: "UTC", GeneratedAt: time.Now()},
		inc,
		[]models.Evidence{{Type: "likely_cause", Content: "netbird tunnel dropped", Source: "llm", Confidence: 0.85}},
		"newly_started",
	)

	lines := strings.Split(card.Description, "\n")
	if len(lines) < 2 {
		t.Fatalf("card description too short:\n%s", card.Description)
	}
	// First line: what and where.
	if !strings.Contains(lines[0], "Monitoring Target Down") || !strings.Contains(lines[0], "last-labs") {
		t.Errorf("first line must name what is down and where, got %q", lines[0])
	}
	if !strings.Contains(strings.ToUpper(lines[0]), "CRITICAL") {
		t.Errorf("first line must state severity, got %q", lines[0])
	}
	// Second line: current incident status and elapsed time.
	if !strings.Contains(lines[1], "Incident open") || !strings.Contains(lines[1], "52m") {
		t.Errorf("second line must state that the incident is open and for how long, got %q", lines[1])
	}
	// Findings follow.
	headlineIdx := strings.Index(card.Description, "Monitoring Target Down")
	causeIdx := strings.Index(card.Description, "Likely cause")
	if causeIdx < headlineIdx {
		t.Errorf("findings must come after the status headline:\n%s", card.Description)
	}

	// The duplicated status fields are gone; the operational extras remain.
	for _, f := range card.Fields {
		switch f.Name {
		case "Status", "Severity", "Environment", "Affected":
			t.Errorf("field %q duplicates the headline", f.Name)
		}
	}
	names := make([]string, 0, len(card.Fields))
	for _, f := range card.Fields {
		names = append(names, f.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "Incident ID") {
		t.Errorf("incident ID must survive for follow-up, got %v", names)
	}
}

func TestIncidentCardReportsObservedAlertStateAndInvestigationLimit(t *testing.T) {
	loc := loadLocation("Asia/Jakarta")
	at := time.Date(2026, 12, 2, 12, 15, 20, 0, loc)
	inc := models.Incident{
		ID: "inc_4cbc65e6", Title: "Ceph OSD High Latency", Target: "osd.0",
		Status: "open", Severity: "warning", StartedAt: at,
	}
	report := models.Report{ReportType: "high_severity", Timezone: "Asia/Jakarta", GeneratedAt: at.Add(2 * time.Minute)}
	evidence := []models.Evidence{
		{Type: "fact", Source: "alert", SourceDetail: "alert events: firing",
			Content: "Alert payload reported Ceph OSD High Latency at 400.45 ms when firing at 12:15:20 WIB."},
		{Type: "fact", Source: "alert", SourceDetail: "condition evaluator=alerts/managed_rule",
			Content: "The authoritative alert source reports the exact condition instance as firing at 2026-12-02 12:16:58 WIB."},
		{Type: "unknown", Source: "system", SourceDetail: "llm_provider_unavailable",
			Content: "Investigation limited. Model provider unavailable."},
	}
	r := &Reporter{config: ReporterConfig{ReportTemplate: "v2"}}
	card := r.buildSingleIncidentEmbed(report, inc, evidence, "high_severity_immediate")
	text := r.generateReportContent(report, []models.Incident{inc}, map[string][]models.Evidence{inc.ID: evidence}, nil, -1)
	for _, body := range []string{text, card.Description} {
		if !strings.Contains(body, "400.45 ms") || !strings.Contains(body, "The model was unavailable for the write-up.") {
			t.Fatalf("missing source observation or provider outcome in %q", body)
		}
	}
	if !strings.Contains(card.Description, "Alert firing when checked at 2026-12-02 12:16:58 WIB") {
		t.Fatalf("missing the source-checked status in %q", card.Description)
	}
}

func TestIncidentStateConflictDoesNotClaimStillDown(t *testing.T) {
	now := time.Now()
	inc := models.Incident{
		ID: "inc_conflict", Title: "Authentik Worker Absent", Status: "open",
		Severity: "critical", StartedAt: now.Add(-20 * time.Minute),
		AffectedServices: []string{"authentik-worker"},
	}
	r := &Reporter{}

	card := r.buildSingleIncidentEmbed(
		models.Report{ReportType: "high_severity", Timezone: "UTC", GeneratedAt: now},
		inc,
		[]models.Evidence{{
			Type: "fact", Content: "Current worker count is 1.", Source: "prometheus",
			SourceDetail: "incident-state reconciliation", Confidence: 1,
		}},
		"newly_started",
	)

	if strings.Contains(card.Description, "Incident open") {
		t.Fatalf("conflicting current telemetry must not be rendered as still down:\n%s", card.Description)
	}
	if !strings.Contains(card.Description, "Incident state may be stale") {
		t.Fatalf("expected stale-state warning:\n%s", card.Description)
	}
}

func TestSingleIncidentEmbedIncludesTarget(t *testing.T) {
	inc := models.Incident{
		ID:               "inc_target_test",
		Title:            "CPU",
		Status:           "open",
		Severity:         "warning",
		Environment:      "production",
		Target:           "last-labs",
		AffectedServices: []string{"system_node"},
		StartedAt:        time.Now().Add(-10 * time.Minute),
	}
	r := &Reporter{}
	card := r.buildSingleIncidentEmbed(
		models.Report{ReportType: "high_severity", Timezone: "UTC", GeneratedAt: time.Now()},
		inc,
		nil,
		"newly_started",
	)

	// Headline must show both target and service when target differs
	if !strings.Contains(card.Description, "last-labs") || !strings.Contains(card.Description, "system\\_node") {
		t.Errorf("headline must state both target and service, got %q", card.Description)
	}

	// Target field must be present
	foundTarget := false
	for _, f := range card.Fields {
		if f.Name == "Target" && f.Value == "last-labs" {
			foundTarget = true
			break
		}
	}
	if !foundTarget {
		t.Errorf("expected Target field in card.Fields, got %+v", card.Fields)
	}
}

func TestHighSeverityReportUsesConfiguredTimezone(t *testing.T) {
	started := time.Date(2026, 11, 23, 11, 35, 10, 0, time.UTC)
	resolved := time.Date(2026, 11, 23, 11, 40, 10, 0, time.UTC)
	generated := time.Date(2026, 11, 23, 11, 47, 28, 0, time.UTC)
	inc := models.Incident{
		ID: "inc_timezone", Title: "CPU", Status: "resolved", Severity: "warning",
		Target: "koba-labs", StartedAt: started, ResolvedAt: resolved,
	}
	report := models.Report{
		ReportType: "high_severity", Timezone: "Asia/Jakarta",
		TemplateVersion: "pamawas-report-v2", GeneratedAt: generated,
	}

	card := (&Reporter{}).buildSingleIncidentEmbed(report, inc, nil, "resolved_during_period")
	fields := make(map[string]string, len(card.Fields))
	for _, field := range card.Fields {
		fields[field.Name] = field.Value
	}

	if fields["Started"] != "2026-11-23 18:35:10 WIB" {
		t.Errorf("started time must use report timezone, got %q", fields["Started"])
	}
	if fields["Resolved"] != "2026-11-23 18:40:10 WIB" {
		t.Errorf("resolved time must use report timezone, got %q", fields["Resolved"])
	}
	if card.Footer == nil || !strings.Contains(card.Footer.Text, "2026-11-23 18:47:28 WIB") {
		t.Errorf("generated time must use report timezone, got %+v", card.Footer)
	}
}

func TestFormatElapsedReadsLikeATriageClock(t *testing.T) {
	cases := map[time.Duration]string{
		5 * time.Second:                "5s",
		4*time.Minute + 12*time.Second: "4m12s",
		52 * time.Minute:               "52m", // not "52m00s": a timer, not a duration
		2*time.Hour + 5*time.Minute:    "2h05m",
		3 * time.Hour:                  "3h",
		26 * time.Hour:                 "1d2h",
		-5 * time.Second:               "0s",
	}
	for in, want := range cases {
		if got := formatElapsed(in); got != want {
			t.Errorf("formatElapsed(%v) = %q, want %q", in, got, want)
		}
	}
}

// TestEmDashesNeverReachACard keeps generated prose from looking generated.
//
// The hypothesis badge used to read "confidence — not confirmed", and incident
// text from the investigator used em dashes throughout. They render as a stray
// line in a proportional font and are the clearest tell that a machine wrote
// the card.
func TestEmDashesNeverReachACard(t *testing.T) {
	got := clipSentence("Possible cause — not confirmed", 200)
	if strings.ContainsAny(got, "—–") {
		t.Fatalf("clipSentence kept a dash: %q", got)
	}
	if got != "Possible cause, not confirmed" {
		t.Errorf("clipSentence = %q", got)
	}

	// A run of dashes must not leave a comma pile behind.
	if got := plainTypography("a — — b"); strings.Contains(got, ",,") {
		t.Errorf("plainTypography left doubled commas: %q", got)
	}
}

// TestSendVerifyReportDeliversTheWhy covers the stale-incident verification card.
//
// The correlator calls this after the investigator verifies an incident that
// went silent past INCIDENT_STALE_AFTER. It must deliver the verdict and its
// evidence — the "why" behind a close-or-keep-open decision.
func TestSendVerifyReportDeliversTheWhy(t *testing.T) {
	r, _, calls := newAlertTestReporter(t, "high")

	resp, err := r.SendVerifyReport(context.Background(), models.VerifyReportPayload{
		ContractVersion: 1,
		IncidentID:      "inc_abc",
		Verdict:         "still_down",
		Title:           "Monitoring Target Down",
		Severity:        "critical",
		Target:          "koba-labs",
		Reason:          "up is still 0; scrape_duration_seconds spiked to 30s.",
		Findings: []models.Evidence{
			{Type: "fact", Content: "up is 0 since 14:20.", Source: "prometheus", Confidence: 1.0},
		},
	})

	if err != nil {
		t.Fatalf("SendVerifyReport error: %v", err)
	}
	if !resp.Sent {
		t.Fatalf("expected the verification card to be sent, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("delivery attempted %d times, want 1", got)
	}
}

func TestSendVerifyReportDeliversInconclusiveWithoutClaimingStillDown(t *testing.T) {
	r, _, calls := newAlertTestReporter(t, "high")

	resp, err := r.SendVerifyReport(context.Background(), models.VerifyReportPayload{
		ContractVersion: 1,
		IncidentID:      "inc_unknown",
		Verdict:         "inconclusive",
		Title:           "Source-owned condition",
		Reason:          "The authoritative condition source was unavailable.",
	})

	if err != nil {
		t.Fatalf("SendVerifyReport error: %v", err)
	}
	if !resp.Sent {
		t.Fatalf("expected the inconclusive verification card to be sent, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("delivery attempted %d times, want 1", got)
	}
}

// TestSendVerifyReportRejectsABadVerdict pins the closed verdict contract.
func TestSendVerifyReportRejectsABadVerdict(t *testing.T) {
	r, _, calls := newAlertTestReporter(t, "high")

	resp, err := r.SendVerifyReport(context.Background(), models.VerifyReportPayload{
		IncidentID: "inc_abc",
		Verdict:    "maybe",
	})
	if err != nil {
		t.Fatalf("SendVerifyReport error: %v", err)
	}
	if !resp.Skipped || resp.Reason != "invalid_request" {
		t.Fatalf("expected invalid_request skip, got %+v", resp)
	}
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Fatalf("delivery attempted %d times for an invalid verdict, want 0", got)
	}
}

// TestAlertCardCarriesSourceAlertContext is the regression test for a card
// that only said which rule fired. The source's summary, description, value,
// context labels and links must reach the reader, without routing noise or
// labels already shown as Target.
func TestAlertCardCarriesSourceAlertContext(t *testing.T) {
	embed := buildAlertEmbed(alertSubject{
		Title: "Kubernetes Node Not Ready", Severity: "critical", Environment: "production",
		Target: "kube-2", Job: "kube_node",
		Summary:     "Nodes Not Ready in kube_cluster: 1",
		Description: "There are currently 1 nodes not in the Ready state.",
		AlertValue:  "1 nodes",
		SourceURL:   "https://grafana.example/alerting/grafana/node_not_ready/view?orgId=1",
		SilenceURL:  "https://grafana.example/alerting/silence/new?matcher=node",
		Labels: map[string]string{
			"domain": "kubernetes", "component": "node", "owner": "platform",
			"cluster": "kube_cluster",
		},
		StartedAt: time.Now().Add(-2 * time.Minute),
	})

	if !strings.Contains(embed.Description, "Nodes Not Ready in kube\\_cluster: 1") {
		t.Errorf("summary missing from description: %q", embed.Description)
	}
	if !strings.Contains(embed.Description, "There are currently 1 nodes not in the Ready state.") {
		t.Errorf("description missing from card: %q", embed.Description)
	}

	fields := map[string]string{}
	for _, field := range embed.Fields {
		fields[field.Name] = field.Value
	}
	if fields["Value"] != "1 nodes" {
		t.Errorf("value field = %q", fields["Value"])
	}
	context := fields["Context"]
	for _, want := range []string{"domain=kubernetes", "component=node", "owner=platform", "cluster=kube\\_cluster"} {
		if !strings.Contains(context, want) {
			t.Errorf("context %q missing %q", context, want)
		}
	}
	links := fields["Links"]
	if !strings.Contains(links, "[Open alert source]") || !strings.Contains(links, "[Silence]") {
		t.Errorf("links field = %q", links)
	}
}

// TestIncidentCardCarriesSourceAlertContext keeps the report path equally
// informative: a report about an incident must say what the source rule
// reported, even when the investigation has nothing to add.
func TestIncidentCardCarriesSourceAlertContext(t *testing.T) {
	inc := models.Incident{
		ID: "inc_1", Title: "PostgreSQL Slow Query", Status: "open", Severity: "warning",
		Environment: "production", Target: "postgres-0", StartedAt: time.Now().Add(-5 * time.Minute),
		AlertSummary:     "PostgreSQL slow query on postgres-0/postgres",
		AlertDescription: "PostgreSQL query averaged more than 1 second across at least 5 calls.",
		AlertValue:       "1.831 seconds/query",
		AlertSourceURL:   "https://grafana.example/alerting/grafana/slow_query/view",
		AlertLabels:      map[string]string{"domain": "database", "component": "postgresql", "cluster": "kube_cluster"},
	}

	embed := buildIncidentEmbed(models.Report{ReportType: "high_severity", Timezone: "UTC"}, inc, nil, "newly_started")
	for _, want := range []string{
		"PostgreSQL slow query on postgres-0/postgres",
		"PostgreSQL query averaged more than 1 second",
		"1.831 seconds/query",
	} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("incident card missing %q:\n%s", want, embed.Description)
		}
	}
	// Labels and links are fields, not description text: a hyperlink inside a
	// description is clipped by the renderer and arrives as half a URL, which
	// is how 35 of 101 stored cards came to hold a broken Silence link.
	fields := map[string]string{}
	for _, field := range embed.Fields {
		fields[field.Name] = field.Value
	}
	if !strings.Contains(fields["Context"], "domain=database") {
		t.Errorf("incident card missing source labels in Context field: %q", fields["Context"])
	}
	if !strings.Contains(fields["Links"], "[Open alert source]") {
		t.Errorf("incident card missing source link in Links field: %q", fields["Links"])
	}
	if strings.Contains(embed.Description, "[Open alert source]") {
		t.Errorf("a hyperlink must not sit in the description, where clipping breaks it:\n%s", embed.Description)
	}
}

// TestAlertContextClassifiesLabelsByShape is the general rule, not a
// per-alert exception. `instance`/`job`/`app_*` are the subject on a node or
// scrape-target alert, but the exporter's identity on a pod or database
// alert. The discriminator is whether a more specific subject label is
// present, so every alert shape in the fleet follows one rule.
func TestAlertContextClassifiesLabelsByShape(t *testing.T) {
	cases := []struct {
		name    string
		subject alertSubject
		want    []string
		reject  []string
	}{
		{
			name: "node alert keeps the scrape job",
			subject: alertSubject{
				Target: "kube-2",
				Labels: map[string]string{
					"domain": "infrastructure", "component": "linux-node", "owner": "platform",
					"cluster": "kube_cluster", "instance": "kube-2", "job": "kube_node",
					"actionable": "true",
				},
			},
			want:   []string{"job=kube\\_node", "domain=infrastructure", "component=linux-node"},
			reject: []string{"instance=", "actionable"},
		},
		{
			name: "pod alert drops the exporter identity",
			subject: alertSubject{
				Target: "services/ecoguardian-544df9bcf9-rnsn4/ecoguardian",
				Job:    "kube_state_metrics",
				Labels: map[string]string{
					"pod": "ecoguardian-544df9bcf9-rnsn4", "container": "ecoguardian",
					"namespace": "services", "node": "kube-1", "reason": "OOMKilled",
					"instance": "10.41.79.188:8080", "job": "kube_state_metrics",
					"app_kubernetes_io_name": "kube-state-metrics",
					"domain":                 "kubernetes", "component": "workload", "owner": "platform",
					"cluster": "kube_cluster", "actionable": "true",
				},
			},
			want:   []string{"reason=OOMKilled", "pod=ecoguardian-544df9bcf9-rnsn4", "namespace=services", "node=kube-1"},
			reject: []string{"kube_state_metrics", "10.41.79.188", "kube-state-metrics", "actionable"},
		},
		{
			name: "database alert drops the postgres exporter",
			subject: alertSubject{
				Target: "postgres-0",
				Labels: map[string]string{
					"datname": "postgres", "user": "postgres", "queryid": "-123",
					"namespace": "db", "node": "kube-1", "instance": "postgres-0", "job": "postgres",
					"domain": "database", "component": "postgresql", "owner": "platform",
					"cluster": "kube_cluster",
				},
			},
			want:   []string{"datname=postgres", "queryid=-123", "namespace=db", "node=kube-1"},
			reject: []string{"job=", "instance="},
		},
		{
			name: "scrape-target alert keeps the workload, drops the scrape job",
			subject: alertSubject{
				Target: "10.0.0.5:9100",
				Labels: map[string]string{
					"instance": "10.0.0.5:9100", "job": "node_exporter",
					"namespace": "monitoring", "pod": "node-exporter-x", "node": "kube-1",
					"domain": "infrastructure", "component": "node-exporter", "owner": "platform",
					"cluster": "kube_cluster",
				},
			},
			want:   []string{"pod=node-exporter-x", "namespace=monitoring", "node=kube-1"},
			reject: []string{"node_exporter", "10.0.0.5"},
		},
		{
			name: "ceph alert drops the duplicate daemon label",
			subject: alertSubject{
				Target: "osd.0",
				Labels: map[string]string{
					"ceph_daemon": "osd.0", "cluster": "ceph_cluster",
					"domain": "storage", "component": "ceph", "owner": "platform",
				},
			},
			want:   []string{"domain=storage", "component=ceph"},
			reject: []string{"osd.0"},
		},
		{
			name: "datasource error drops query plumbing",
			subject: alertSubject{
				Labels: map[string]string{
					"datasource_uid": "grafana-uid", "ref_id": "A",
					"domain": "observability", "component": "grafana", "owner": "platform",
					"alertname": "DatasourceError", "actionable": "true",
				},
			},
			want:   []string{"domain=observability", "component=grafana"},
			reject: []string{"grafana-uid", "ref_id", "alertname", "actionable"},
		},
		{
			name: "mysql alert keeps the replica's master, drops the exporter",
			subject: alertSubject{
				Target: "mariadb-0",
				Labels: map[string]string{
					"instance": "mariadb-0", "job": "mysqld_exporter", "master_host": "db-master",
					"platform": "kubernetes", "cluster": "kube_cluster",
					"domain": "database", "component": "mysql", "owner": "platform",
				},
			},
			want:   []string{"db-master", "platform=kubernetes"},
			reject: []string{"mysqld_exporter", "instance="},
		},
		{
			name: "proxmox host keeps its id",
			subject: alertSubject{
				Labels: map[string]string{
					"id": "node1", "cluster": "proxmox",
					"domain": "infrastructure", "component": "proxmox", "owner": "platform",
				},
			},
			want: []string{"id=node1", "cluster=proxmox"},
		},
		{
			name: "certificate alert drops the kube-state-metrics identity",
			subject: alertSubject{
				Labels: map[string]string{
					"name": "my-cert", "namespace": "services",
					"instance": "10.41.79.188:8080", "job": "kube_state_metrics",
					"app_kubernetes_io_name": "kube-state-metrics",
					"domain":                 "kubernetes", "component": "certificates", "owner": "platform",
					"cluster": "kube_cluster",
				},
			},
			want:   []string{"name=my-cert", "namespace=services"},
			reject: []string{"kube_state_metrics", "10.41.79.188", "kube-state-metrics"},
		},
		{
			name: "mikrotik alert keeps the device, drops the exporter",
			subject: alertSubject{
				Labels: map[string]string{
					"routerboard_name": "hq-router", "instance": "192.168.1.1", "job": "mikrotik",
					"domain": "network", "component": "mikrotik", "owner": "platform",
				},
			},
			want:   []string{"routerboard\\_name=hq-router"},
			reject: []string{"192.168.1.1", "job=mikrotik"},
		},
		{
			name: "ubiquiti alert keeps the station, drops the exporter",
			subject: alertSubject{
				Labels: map[string]string{
					"ubntStaName": "ap-1", "ubntStaMac": "aa:bb:cc:dd:ee:ff",
					"instance": "10.0.0.2", "job": "unifi",
					"domain": "network", "component": "ubiquiti", "owner": "platform",
				},
			},
			want:   []string{"ubntStaName=ap-1", "ubntStaMac=aa:bb:cc:dd:ee:ff"},
			reject: []string{"10.0.0.2", "job=unifi"},
		},
		{
			name: "ceph pool alert keeps the pool id",
			subject: alertSubject{
				Labels: map[string]string{
					"pool_id": "3", "cluster": "ceph_cluster",
					"domain": "storage", "component": "ceph", "owner": "platform",
				},
			},
			want: []string{"pool\\_id=3", "domain=storage"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := tc.subject.contextLabelLine()
			for _, want := range tc.want {
				if !strings.Contains(line, want) {
					t.Errorf("context %q missing %q", line, want)
				}
			}
			for _, reject := range tc.reject {
				if strings.Contains(line, reject) {
					t.Errorf("context %q must not contain %q", line, reject)
				}
			}
		})
	}
}

// TestCardsCollapseHarnessGaps keeps internal coverage diagnostics out of the
// reader-facing narrative. A partial investigation is still useful; a list of
// "turn budget exhausted" / "selector did not validate" lines is not.
func TestCardsCollapseHarnessGaps(t *testing.T) {
	evList := []models.Evidence{
		{ID: "f1", Type: "fact", Content: "apply latency peaked at 283 ms", Source: "prometheus", Confidence: 1},
		{ID: "g1", Type: "unknown", Content: "Investigation exhausted its turn budget without submitting findings.", Source: "system"},
		{ID: "g2", Type: "unknown", Content: "Loki target discovery did not validate an exact selector. No data query ran.", Source: "system"},
		{ID: "g3", Type: "unknown", Content: "Prometheus queries were blocked by scope or admission checks.", Source: "system"},
		{ID: "a1", Type: "recommendation", Content: "Check pve2 disk queue depth", Source: "system"},
	}

	embed := buildSingleIncidentEmbedForTest(models.Incident{
		ID: "inc_1", Title: "Ceph OSD High Latency", Status: "open",
		Severity: "warning", StartedAt: time.Now().Add(-time.Minute),
	}, evList)

	for _, raw := range []string{"exhausted its turn budget", "did not validate an exact selector", "blocked by scope"} {
		if strings.Contains(embed.Description, raw) {
			t.Errorf("card leaked harness diagnostic %q:\n%s", raw, embed.Description)
		}
	}
	for _, want := range []string{"Investigation incomplete", "Prometheus had no relevant observation", "Logs were unavailable", "Check pve2 disk queue depth"} {
		if !strings.Contains(embed.Description, want) {
			t.Errorf("card missing %q:\n%s", want, embed.Description)
		}
	}

	multi := formatIncidentFindings(models.Incident{}, evList)
	if strings.Contains(multi, "exhausted its turn budget") {
		t.Errorf("multi-incident card leaked harness diagnostic:\n%s", multi)
	}
	if !strings.Contains(multi, "Investigation incomplete") {
		t.Errorf("multi-incident card missing the collapsed notice:\n%s", multi)
	}
}

func TestIncidentCardWithoutFindingsUsesSourceObservationAndNextCheck(t *testing.T) {
	inc := models.Incident{
		Title: "Kubernetes Container OOMKilled", Target: "jobs/worker/runner",
		AlertValue: "reason=OOMKilled",
	}
	card := buildIncidentEmbed(models.Report{}, inc, nil, "")
	for _, want := range []string{
		"What we know", "reason=OOMKilled", "Cause not established", "Investigation incomplete",
		"Next check", "jobs/worker/runner at the incident onset",
	} {
		if !strings.Contains(card.Description, want) {
			t.Errorf("card missing %q:\n%s", want, card.Description)
		}
	}
}

// TestCardNeverContainsAClippedLink pins the defect that appeared in 35 of the
// 101 stored Discord payloads: the alert-context block was assembled and then
// clipped at 700 runes, which cut the silence URL mid-query-string and left
// Discord rendering the remainder as literal `%3D`-filled text.
//
// The card cannot be clipped inside a link now, because no link is in the
// description: both actions are a field value.
func TestCardNeverContainsAClippedLink(t *testing.T) {
	longSilence := "https://grafana.example/alerting/silence/new?alertmanager=grafana" +
		strings.Repeat("&matcher=key%3Dvalue", 40) + "&orgId=1"
	inc := models.Incident{
		ID: "inc_link", Title: "Cloudflare Tunnel Request Errors", Status: "open",
		Severity: "warning", Target: "10.41.34.33:2000", StartedAt: time.Now().Add(-4 * time.Minute),
		AlertSummary:     strings.Repeat("Cloudflare tunnel request errors on a long pod name ", 8),
		AlertDescription: strings.Repeat("Cloudflared has recorded more than 5 tunnel request errors. ", 8),
		AlertValue:       "6 errors/5m",
		AlertSourceURL:   "https://grafana.example/alerting/grafana/cloudflared_request_errors_high/view?orgId=1",
		AlertSilenceURL:  longSilence,
		AlertLabels:      map[string]string{"pod": "homelab-tunnel-ygnv-869f8fb8fd-fr7n7", "domain": "applications"},
	}

	card := buildIncidentEmbed(models.Report{ReportType: "high_severity", Timezone: "UTC"}, inc, nil, "newly_started")

	// Every markdown link in the description must have a closing paren on the
	// same line. A link that does not is one Discord will print literally.
	for _, line := range strings.Split(card.Description, "\n") {
		depth := 0
		for i := 0; i < len(line); i++ {
			switch line[i] {
			case '[':
				depth++
			case ']':
				if depth > 0 {
					depth--
				}
			}
		}
		if open := strings.Count(line, "]("); open > 0 && strings.Count(line, ")") < open {
			t.Errorf("description contains an unclosed markdown link: %q", line)
		}
	}
	if strings.Contains(card.Description, "…") && strings.Contains(card.Description, "](") {
		t.Errorf("a link was present in a clipped description:\n%s", card.Description)
	}

	// The links themselves survive intact in their own field. A link is either
	// admitted whole or omitted: the long silence URL in this case exceeds the
	// field budget, so the short source link must still be there and the
	// silence link must not appear half-written.
	var links string
	for _, f := range card.Fields {
		if f.Name == "Links" {
			links = f.Value
		}
	}
	if !strings.Contains(links, "](") {
		t.Fatalf("expected at least the source link in the Links field, got %q", links)
	}
	if strings.Contains(links, "[Silence](") && !strings.Contains(links, longSilence+")") {
		t.Errorf("silence link was admitted but clipped; it must be whole or absent:\n%s", links)
	}
	// Whatever links are present must be complete: every "](" needs its ")".
	if o := strings.Count(links, "]("); strings.Count(links, ")") < o {
		t.Errorf("Links field contains an unclosed link:\n%s", links)
	}
}

// TestShortSilenceLinkIsKeptWhole is the counterpart: a silence URL that fits
// the field budget must still be delivered, not dropped defensively.
func TestShortSilenceLinkIsKeptWhole(t *testing.T) {
	silence := "https://grafana.example/alerting/silence/new?matcher=alertname%3DNodeDown&orgId=1"
	inc := models.Incident{
		ID: "inc_short", Title: "Node Down", Status: "open", Severity: "critical",
		Target: "armbian-1", StartedAt: time.Now().Add(-2 * time.Minute),
		AlertSourceURL:  "https://grafana.example/alerting/grafana/node_down/view?orgId=1",
		AlertSilenceURL: silence,
	}
	card := buildIncidentEmbed(models.Report{ReportType: "high_severity", Timezone: "UTC"}, inc, nil, "newly_started")
	var links string
	for _, f := range card.Fields {
		if f.Name == "Links" {
			links = f.Value
		}
	}
	if !strings.Contains(links, "[Silence]("+silence+")") {
		t.Errorf("a silence link that fits must be delivered whole, got:\n%s", links)
	}
}

// TestSupportingEvidenceIsCappedAndDeduplicated pins the evidence budget.
//
// Across the stored corpus 50% of every card was evidence and 14% of cards
// carried an exact duplicate, because the same series is re-queried through
// several windows. The card shows a few distinct observations; the rest stays
// on /api/v1/incidents/{id}/findings.
func TestSupportingEvidenceIsCappedAndDeduplicated(t *testing.T) {
	evList := []models.Evidence{
		{ID: "f1", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Pve memory usage as a share of pve memory size (instance=10.1.1.3) peaked at 92.13% at 10:43:40 WIB; the last queried value was 92.12% at 10:44:40 WIB."},
		{ID: "f2", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Pve memory usage as a share of pve memory size (instance=10.1.1.3) peaked at 92.13% at 10:43:40 WIB; the last queried value was 92.12% at 10:44:40 WIB."},
		{ID: "f3", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Pve memory usage as a share of pve memory size (instance=10.1.1.3) peaked at 92.13% at 10:43:52 WIB; the last queried value was 92.12% at 10:44:52 WIB."},
		{ID: "f4", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Node load average peaked at 0 at 10:43:40 WIB; the last queried value was 0 at 10:44:40 WIB."},
		{ID: "f5", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Node disk latency peaked at 410 ms at 10:43:40 WIB; the last queried value was 380 ms at 10:44:40 WIB."},
		{ID: "f6", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Node swap in use peaked at 2.4 GiB at 10:43:40 WIB; the last queried value was 2.4 GiB at 10:44:40 WIB."},
		{ID: "f7", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Node iowait peaked at 14.2% at 10:43:40 WIB; the last queried value was 13.9% at 10:44:40 WIB."},
		{ID: "f8", Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Node conntrack entries peaked at 51,220 at 10:43:40 WIB; the last queried value was 51,208 at 10:44:40 WIB."},
	}

	out := formatIncidentFindings(models.Incident{Title: "Proxmox Host High Memory"}, evList)

	capLine := strings.Index(out, "**Supporting evidence**")
	if capLine < 0 {
		t.Fatalf("expected a supporting evidence section:\n%s", out)
	}
	bullets := 0
	for _, line := range strings.Split(out[capLine:], "\n") {
		if strings.HasPrefix(line, "• ") {
			bullets++
		}
	}
	if bullets > cardSupportingLimit {
		t.Errorf("evidence not capped: %d bullets rendered, limit is %d:\n%s", bullets, cardSupportingLimit, out)
	}
	if strings.Count(out, "Pve memory usage as a share of pve memory size") > 1 {
		t.Errorf("the same series was rendered more than once:\n%s", out)
	}
	if strings.Contains(out, "peaked at 0 ") {
		t.Errorf("a zero-valued series was rendered as evidence:\n%s", out)
	}
}

// TestAlertRestatementsAreNotRenderedAsEvidence pins the largest single source
// of card text: the alert's own summary, value and firing state, previously
// reprinted as facts beneath a block that already showed them.
func TestAlertRestatementsAreNotRenderedAsEvidence(t *testing.T) {
	inc := models.Incident{
		Title: "Cloudflare Tunnel Request Errors", Target: "10.41.34.33:2000",
		AlertSummary: "Cloudflare tunnel request errors on homelab-tunnel-ygnv",
		AlertValue:   "6 errors/5m",
	}
	evList := []models.Evidence{
		{Type: "fact", Source: "alert", SourceDetail: "alert events: evt_1",
			Content: "Alert payload reported Cloudflare Tunnel Request Errors at 6 errors/5m when firing at 01:26:10 WIB."},
		{Type: "fact", Source: "alert", SourceDetail: "condition evaluator=alerts/managed_rule",
			Content: "The authoritative alert source reports the exact condition instance as firing at 2026-12-14 01:27:59 WIB."},
		{Type: "fact", Source: "prometheus", Confidence: 1,
			Content: "Cloudflared tunnel request errors peaked at 0.02 per second at 01:26:10 WIB."},
	}

	out := formatIncidentFindings(inc, evList)

	if strings.Contains(out, "Alert payload reported") {
		t.Errorf("alert payload restatement rendered as a finding:\n%s", out)
	}
	if strings.Contains(out, "The authoritative alert source reports") {
		t.Errorf("condition-evaluator restatement rendered as a finding:\n%s", out)
	}
	if !strings.Contains(out, "Cloudflared tunnel request errors") {
		t.Errorf("the actual observation was dropped:\n%s", out)
	}
}

// TestCauseVerdictIsNeverAFixedSentence pins that the verdict carries either a
// conclusion or a plain statement that there is none.
//
// The previous card printed "The proposed mechanism still needs confirmation."
// on 32% of stored cards and "Root cause unknown. Available observations
// establish the symptom." on 65%. A fixed sentence in the verdict slot reads as
// a finding and is not one.
func TestCauseVerdictIsNeverAFixedSentence(t *testing.T) {
	cases := []struct {
		name     string
		evidence []models.Evidence
		want     []string
	}{
		{
			name:     "no evidence",
			evidence: nil,
			want:     []string{"Cause not established"},
		},
		{
			name:     "likely cause carries confidence",
			evidence: []models.Evidence{{Type: "likely_cause", Content: "Upstream closed the connection", Source: "llm", Confidence: 0.75}},
			want:     []string{"Likely cause", "75% confidence", "Upstream closed the connection"},
		},
		{
			name:     "hypothesis is labelled unconfirmed",
			evidence: []models.Evidence{{Type: "hypothesis", Content: "Storage contention", Source: "llm", Confidence: 0.35}},
			want:     []string{"Possible cause", "unconfirmed", "35% confidence"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := formatIncidentFindings(models.Incident{Title: "Ceph OSD High Latency"}, tc.evidence)
			for _, banned := range []string{
				"The proposed mechanism still needs confirmation.",
				"The causal mechanism is unestablished.",
				"What is not established",
			} {
				if strings.Contains(out, banned) {
					t.Errorf("boilerplate verdict %q survived:\n%s", banned, out)
				}
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("verdict missing %q:\n%s", want, out)
				}
			}
		})
	}
}

// TestClockStrippingKeepsGenuinelyDifferentObservations guards the dedupe key:
// it must collapse re-queries of one series without merging two observations
// that measured different things.
func TestClockStrippingKeepsGenuinelyDifferentObservations(t *testing.T) {
	same := observationKey("up=0 at 01:21:10 WIB; 3 of 5 samples failed")
	sameWindow := observationKey("up=0 at 01:28:47 WIB; 3 of 5 samples failed")
	if same != sameWindow {
		t.Errorf("the same observation through two windows must compare equal:\n  %q\n  %q", same, sameWindow)
	}

	different := observationKey("up=0 at 01:21:10 WIB; 4 of 5 samples failed")
	if same == different {
		t.Errorf("observations with different counts must not collapse: %q", same)
	}

	distinctValues := observationKey("latency peaked at 410 ms at 10:43:40 WIB")
	otherValues := observationKey("latency peaked at 380 ms at 10:43:40 WIB")
	if distinctValues == otherValues {
		t.Errorf("observations with different values must not collapse: %q", distinctValues)
	}
}

// TestEvidenceClipsAtSentenceBoundaries pins the readability fix for supporting
// evidence. Evidence facts are several short sentences; clipping at a word
// boundary produced bullets that ended in dangling fragments like "The…" and
// "This was measured within the…", which read as corruption rather than an
// excerpt. A bullet must end on a complete sentence, or fall back to a word
// boundary cut only when the first sentence alone exceeds the budget.
func TestEvidenceClipsAtSentenceBoundaries(t *testing.T) {
	long := "Traefik open connections (entrypoint=https, instance=10.41.34.49:8899) peaked at 37 (unit unknown) at 13:27:40 WIB; the last queried value was 32 at 13:28:40 WIB. The last sample before onset was 8 at 13:26:40 WIB. The lowest sample during the incident was 22 at 13:27:40 WIB. This was measured within the incident's cluster."
	got := clipSentences(long, cardEvidenceLimit)

	if len([]rune(got)) > cardEvidenceLimit {
		t.Fatalf("clip exceeded the limit: %d runes", len([]rune(got)))
	}
	if !strings.HasSuffix(got, ".") {
		t.Errorf("a multi-sentence bullet must end on a complete sentence, got %q", got)
	}
	if strings.Contains(got, "The…") || strings.Contains(got, "This was measured within the…") {
		t.Errorf("dangling fragment survived clipping: %q", got)
	}
	// A decimal point must not split a sentence.
	if strings.Contains(got, "49. ") || strings.Contains(got, "37. ") {
		t.Errorf("decimal point split a sentence: %q", got)
	}

	// One long sentence with no sentence boundary falls back to a word cut.
	oneSentence := "The node ran out of memory because the wazuh container leaked heap steadily for a very long time without any alert firing at all"
	short := clipSentences(oneSentence, 30)
	if !strings.HasSuffix(short, "…") || len([]rune(short)) > 31 {
		t.Errorf("single long sentence must fall back to a word-boundary clip, got %q", short)
	}
}

// TestAlertContextIsQuotedAndNotDoubleEscaped pins two formatting defects seen
// in delivered payloads: source-rule annotations arrived double-escaped
// ("kube\\\_cluster") because clipSentence already escapes markdown, and the
// quoted alert text ran straight into the investigation bullet with no visual
// separation.
func TestAlertContextIsQuotedAndNotDoubleEscaped(t *testing.T) {
	inc := models.Incident{
		ID: "inc_q", Title: "Pods Pending", Status: "open", Severity: "warning",
		StartedAt:    time.Now().Add(-5 * time.Minute),
		AlertSummary: "Pods Pending in kube_cluster: 1",
		AlertValue:   "1 pods",
	}
	card := buildIncidentEmbed(models.Report{ReportType: "high_severity", Timezone: "UTC"}, inc, nil, "newly_started")

	if strings.Contains(card.Description, `kube\\\_cluster`) {
		t.Errorf("alert summary was double-escaped:\n%s", card.Description)
	}
	if !strings.Contains(card.Description, `> **Pods Pending in kube\_cluster: 1**`) {
		t.Errorf("alert summary must be a quoted block:\n%s", card.Description)
	}
	if !strings.Contains(card.Description, "> **Value:** 1 pods") {
		t.Errorf("alert value must be part of the quoted block:\n%s", card.Description)
	}
}
