package service

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Pamawas/pamawas-reporter/models"
)

// TestCorpusRendering is a measurement harness, not an assertion: it re-renders
// every stored incident through the current card builder so the effect of a
// rendering change can be compared against what was actually delivered.
//
// Enable explicitly:
//
//	PAMAWAS_CORPUS=/tmp/pamawas_analysis/cards_dump.txt \
//	  go test ./service -run TestCorpusRendering -v
func TestCorpusRendering(t *testing.T) {
	path := os.Getenv("PAMAWAS_CORPUS")
	if path == "" {
		t.Skip("set PAMAWAS_CORPUS to a dump to run the corpus measurement")
	}

	type card struct {
		Incident        jsonIncident   `json:"incident"`
		InclusionReason string         `json:"inclusion_reason"`
		RunID           string         `json:"run_id"`
		Evidence        []jsonEvidence `json:"evidence"`
	}
	type row struct {
		ReportID string
		At       time.Time
		Type     string
		TZ       string
		Card     card
	}

	var rows []row
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open dump: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		parts := strings.Split(line, "\x02")
		if len(parts) < 5 {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(parts[4], "\\n", ""))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		var c card
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		at, _ := time.Parse("2006-01-02 15:04:05.999999-07", parts[1])
		rows = append(rows, row{ReportID: parts[0], At: at, Type: parts[2], TZ: parts[3], Card: c})
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	var sizes []int
	var bullets, cards, withLink int
	var evidenceShare []float64
	byType := map[string][]int{}

	for _, r := range rows {
		inc := r.Card.Incident.toModel()
		ev := make([]models.Evidence, 0, len(r.Card.Evidence))
		for _, e := range r.Card.Evidence {
			ev = append(ev, e.toModel())
		}
		report := models.Report{
			ID: r.ReportID, ReportType: r.Type, Timezone: r.TZ,
			TemplateVersion: "pamawas-report-v2", GeneratedAt: r.At,
		}
		rep := &Reporter{config: ReporterConfig{HighSeverityThreshold: "high"}}
		embed := rep.buildSingleIncidentEmbed(report, inc, ev, r.Card.InclusionReason)

		text := embed.Title + "\n" + embed.Description
		sizes = append(sizes, len(text))
		byType[r.Type] = append(byType[r.Type], len(text))
		cards++

		var evChars int
		for _, line := range strings.Split(embed.Description, "\n") {
			if strings.HasPrefix(line, "• ") {
				bullets++
				evChars += len(line)
			}
		}
		if len(embed.Description) > 0 {
			evidenceShare = append(evidenceShare, float64(evChars)/float64(len(embed.Description)))
		}
		for _, f := range embed.Fields {
			if f.Name == "Links" {
				withLink++
			}
		}
		// A link inside the description would be at risk of clipping again.
		if strings.Contains(embed.Description, "](") {
			t.Errorf("card %s still carries a hyperlink in its description", r.ReportID[:8])
		}
	}

	sort.Ints(sizes)
	pct := func(p float64) int { return sizes[int(float64(len(sizes)-1)*p)] }
	sort.Float64s(evidenceShare)
	medShare := 0.0
	if len(evidenceShare) > 0 {
		medShare = evidenceShare[len(evidenceShare)/2]
	}

	t.Logf("cards rendered: %d", cards)
	t.Logf("text chars  min=%d med=%d p90=%d max=%d", sizes[0], pct(.5), pct(.9), sizes[len(sizes)-1])
	t.Logf("bullet lines total=%d avg=%.1f per card", bullets, float64(bullets)/float64(cards))
	t.Logf("median share of description that is evidence bullets: %.0f%%", medShare*100)
	t.Logf("cards with a Links field: %d/%d", withLink, cards)
	for typ, s := range byType {
		sort.Ints(s)
		t.Logf("  %-14s n=%3d med=%4d max=%4d", typ, len(s), s[len(s)/2], s[len(s)-1])
	}
}

type jsonIncident struct {
	ID                 string            `json:"id"`
	Title              string            `json:"title"`
	Status             string            `json:"status"`
	Severity           string            `json:"severity"`
	Environment        string            `json:"environment"`
	AffectedServices   []string          `json:"affected_services"`
	StartedAt          time.Time         `json:"started_at"`
	LastEventAt        time.Time         `json:"last_event_at"`
	ResolvedAt         *time.Time        `json:"resolved_at"`
	AlertSummary       string            `json:"alert_summary"`
	AlertDescription   string            `json:"alert_description"`
	AlertValue         string            `json:"alert_value"`
	AlertSourceURL     string            `json:"alert_source_url"`
	AlertSilenceURL    string            `json:"alert_silence_url"`
	AlertLabels        map[string]string `json:"alert_labels"`
	CorrelationPolicy  string            `json:"correlation_policy"`
	CorrelationVersion string            `json:"correlation_version"`
}

func (j jsonIncident) toModel() models.Incident {
	inc := models.Incident{
		ID: j.ID, Title: j.Title, Status: j.Status, Severity: j.Severity,
		Environment: j.Environment, AffectedServices: j.AffectedServices,
		StartedAt: j.StartedAt, LastEventAt: j.LastEventAt,
		AlertSummary: j.AlertSummary, AlertDescription: j.AlertDescription,
		AlertValue: j.AlertValue, AlertSourceURL: j.AlertSourceURL,
		AlertSilenceURL: j.AlertSilenceURL, AlertLabels: j.AlertLabels,
		CorrelationPolicy: j.CorrelationPolicy,
	}
	if j.ResolvedAt != nil {
		inc.ResolvedAt = *j.ResolvedAt
	}
	if len(inc.AffectedServices) > 0 {
		inc.Target = inc.AffectedServices[0]
	}
	return inc
}

type jsonEvidence struct {
	ID           string  `json:"id"`
	IncidentID   string  `json:"incident_id"`
	RunID        string  `json:"run_id"`
	Type         string  `json:"type"`
	Content      string  `json:"content"`
	Source       string  `json:"source"`
	SourceDetail string  `json:"source_detail"`
	Confidence   float64 `json:"confidence"`
	Ordinal      int     `json:"ordinal"`
}

func (j jsonEvidence) toModel() models.Evidence {
	return models.Evidence{
		ID: j.ID, IncidentID: j.IncidentID, RunID: j.RunID, Type: j.Type,
		Content: j.Content, Source: j.Source, SourceDetail: j.SourceDetail,
		Confidence: j.Confidence, Ordinal: j.Ordinal,
	}
}

var _ = fmt.Sprintf
