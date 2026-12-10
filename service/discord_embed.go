package service

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/Pamawas/pamawas-reporter/models"
)

// Discord renders reports as embeds rather than plain text.
//
// A text template cannot draw a box: Discord uses a proportional font, so the
// `┌─│└` characters the v2 template emits never line up and the card spills
// across the channel. Embeds are the only construct that produces a real
// bordered card — a colored bar down the left edge, a boxed body, and bold
// field labels.
//
// Embeds are built from the structured report data (incidents, evidence,
// inclusion reasons) rather than by parsing the rendered text, so the Discord
// presentation stays independent of the text template used for Telegram and
// email. The data is re-read for every delivery attempt, which also makes
// retried deliveries render identically to the first attempt.

// Discord API limits. Exceeding any of these rejects the whole message.
const (
	discordMaxEmbeds      = 10
	discordMaxTitle       = 256
	discordMaxDescription = 4096
	discordMaxFields      = 25
	discordMaxFieldName   = 256
	discordMaxFieldValue  = 1024
	discordMaxFooter      = 2048
)

// How much of an open condition's cause and action reach the morning digest.
//
// One line each, clipped: the digest is scanned, not read. The full findings
// stay in the database and are served per incident on demand.
const (
	digestCauseLimit       = 180
	digestActionLimit      = 140
	digestObservationLimit = 140

	// Per-item limits on a single-incident card. Generous, because this card is
	// the one place a reader expects detail — but bounded, because one runaway
	// finding (a 6KB block of model working notes) would consume the whole
	// 4096-character description and truncate every finding after it. The full
	// text is never lost: it is served by /api/v1/incidents/{id}/findings.
	cardCauseLimit    = 900
	cardActionLimit   = 400
	cardEvidenceLimit = 500
)

// Discord embed colors (colored bar down the left edge).
const (
	discordColorResolved = 0x2ECC71 // green
	discordColorCritical = 0xE74C3C // red
	discordColorHigh     = 0xE67E22 // orange
	discordColorWarning  = 0xF1C40F // yellow
	discordColorInfo     = 0x3498DB // blue
	discordColorNeutral  = 0x95A5A6 // gray
)

// discordEmbedField is one bold label / value pair inside an embed.
type discordEmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// discordEmbedFooter is the small gray line at the bottom of an embed.
type discordEmbedFooter struct {
	Text string `json:"text"`
}

// discordEmbed is a single bordered card.
type discordEmbed struct {
	Title       string              `json:"title,omitempty"`
	Description string              `json:"description,omitempty"`
	Color       int                 `json:"color"`
	Fields      []discordEmbedField `json:"fields,omitempty"`
	Footer      *discordEmbedFooter `json:"footer,omitempty"`
	Timestamp   string              `json:"timestamp,omitempty"`
}

// discordMessage is the webhook payload.
type discordMessage struct {
	Username string         `json:"username"`
	Embeds   []discordEmbed `json:"embeds"`
}

// buildDiscordMessage renders a report as Discord embeds.
//
// The three report shapes are read in different circumstances, so they render
// differently:
//
//   - daily: a morning digest. ONE card listing what happened, with a detail
//     card only for incidents that still need attention.
//   - single incident: ONE card with the triage order (cause, actions,
//     evidence), because it is read by whoever is on call right now.
//   - multi-incident immediate: a summary card plus one card per incident.
func (r *Reporter) buildDiscordMessage(ctx context.Context, report models.Report) (*discordMessage, error) {
	incidents, inclusionReasons, err := r.loadReportIncidents(ctx, report.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to load report incidents: %w", err)
	}

	evidence, err := r.loadEvidenceForReport(ctx, report.ID)
	if err != nil {
		if report.ReportType != "daily" {
			return nil, fmt.Errorf("failed to load evidence: %w", err)
		}
		log.Error().Err(err).Msg("Failed to load findings for daily digest")
	}
	return r.renderDiscordMessage(report, incidents, inclusionReasons, evidence, -1), nil
}

func (r *Reporter) renderDiscordMessage(report models.Report, incidents []models.Incident, inclusionReasons map[string]string, evidence map[string][]models.Evidence, availability float64) *discordMessage {
	if report.ReportType == "daily" {
		return &discordMessage{
			Username: "Pamawas Reporter",
			Embeds:   []discordEmbed{r.buildDailyDigestEmbed(report, incidents, evidence, availability)},
		}
	}
	if len(incidents) == 1 {
		inc := incidents[0]
		return &discordMessage{
			Username: "Pamawas Reporter",
			Embeds: []discordEmbed{
				r.buildSingleIncidentEmbed(report, inc, evidence[inc.ID], inclusionReasons[inc.ID]),
			},
		}
	}

	embeds := []discordEmbed{r.buildSummaryEmbed(report, incidents)}
	for _, inc := range incidents {
		if len(embeds) >= discordMaxEmbeds {
			log.Warn().
				Str("report_id", report.ID).
				Int("omitted", len(incidents)-len(embeds)+1).
				Msg("Discord embed limit reached; remaining incidents omitted from the card view")
			break
		}
		embeds = append(embeds, buildIncidentEmbed(report, inc, evidence[inc.ID], inclusionReasons[inc.ID]))
	}

	return &discordMessage{Username: "Pamawas Reporter", Embeds: embeds}
}

// buildDailyDigestMessage renders the daily report as ONE morning digest card.
//
// A daily report is read on a phone before coffee. It was previously emitted as
// a summary card plus a full card per incident, each carrying the complete
// investigation transcript; forty incidents became forty-odd cards of scrolling
// in which the one incident still open was impossible to find.
//
// The digest answers the three questions a reader actually has, in order: what
// is still broken, what recovered, and what happened overall. It is deliberately
// a single message: webhooks cannot create threads (thread_name only works in
// forum channels), so anything posted as "detail" would land in the channel and
// recreate the wall of text.
func (r *Reporter) buildDailyDigestEmbed(report models.Report, incidents []models.Incident, evidence map[string][]models.Evidence, availability float64) discordEmbed {
	open, recovered := splitByStatus(incidents)
	recovered, after := splitRecoveriesAtPeriodEnd(report, recovered)

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s\n%s\n", escapeDiscordMarkdown(r.availabilityLine(availability)), escapeDiscordMarkdown(deterministicDailySummary(incidents)))

	// Needs-attention incidents are listed individually: each one is a thing
	// someone must decide about today. Recovered ones are grouped by condition,
	// because "Monitoring Target Down ×12" is what a reader needs from history,
	// not twelve identical lines.
	//
	digestOpenSection(&sb, open, evidence)
	digestLateRecoveries(&sb, after, loadLocation(report.Timezone))
	digestRecoveredSection(&sb, recovered)

	if len(incidents) == 0 {
		sb.WriteString("\nNothing to report.")
	}

	// Red while anything is still open, green once everything recovered.
	color := discordColorResolved
	if len(open) > 0 {
		color = discordColorCritical
	}

	return discordEmbed{
		Title:       truncateRunes(fmt.Sprintf("📅 Daily Report · %s", report.PeriodStart.In(loadLocation(report.Timezone)).Format("2006-01-02")), discordMaxTitle),
		Description: truncateRunes(sb.String(), discordMaxDescription),
		Color:       color,
		Footer:      reportFooter(report),
		Timestamp:   report.GeneratedAt.UTC().Format(time.RFC3339),
	}
}

func digestLateRecoveries(sb *strings.Builder, incidents []models.Incident, loc *time.Location) {
	if len(incidents) == 0 {
		return
	}
	sb.WriteString("\n**✅ Recovered after the reporting period**\n")
	for i, inc := range incidents {
		if sb.Len() > discordMaxDescription-200 {
			fmt.Fprintf(sb, "• _… and %d more incidents_\n", len(incidents)-i)
			return
		}
		fmt.Fprintf(sb, "• %s **%s** · %s · %s\n", severityColor(inc.Severity),
			escapeDiscordMarkdown(inc.Title), escapeDiscordMarkdown(affectedLabel(inc)),
			inc.ResolvedAt.In(loc).Format("2006-01-02 15:04:05 MST"))
	}
}

// digestOpenSection writes incidents that still need attention, grouped by
// condition.
//
// Correlation can open several incidents for one condition (the same target
// flapping), and listing each one separately produced ten identical lines in a
// real report. Grouping shows the reader that it is one problem, how many times
// it reopened, and how long the earliest instance has been open — which is the
// number that matters.
//
// Each group also carries its most likely cause and the first recommended
// action, on two indented lines. That is the whole reason the investigation
// runs: an on-call reader needs to know what to do about the open condition,
// and a bare "still open" line made them open a second card to find out.
func digestOpenSection(sb *strings.Builder, open []models.Incident, evidence map[string][]models.Evidence) {
	if len(open) == 0 {
		return
	}

	type group struct {
		title    string
		severity string
		affected []string
		count    int
		earliest time.Time
		latest   models.Incident
	}
	var order []string
	groups := make(map[string]*group)

	for _, inc := range open {
		key := inc.Title + "\x00" + affectedLabel(inc)
		g, ok := groups[key]
		if !ok {
			g = &group{title: inc.Title, severity: inc.Severity,
				affected: inc.AffectedServices, earliest: inc.StartedAt,
				latest: inc}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		if inc.StartedAt.Before(g.earliest) {
			g.earliest = inc.StartedAt
		}
		if inc.StartedAt.After(g.latest.StartedAt) {
			g.latest = inc
		}
	}

	fmt.Fprintf(sb, "\n**🔴 Needs attention**\n")
	for i, key := range order {
		g := groups[key]
		var row strings.Builder
		fmt.Fprintf(&row, "• %s **%s**", severityColor(g.severity), clipSentence(g.title, digestObservationLimit))
		if affected := strings.Join(g.affected, ", "); affected != "" {
			fmt.Fprintf(&row, " · %s", clipSentence(affected, digestObservationLimit))
		}
		fmt.Fprintf(&row, " · open since %s", g.earliest.UTC().Format("15:04 UTC"))
		if g.count > 1 {
			fmt.Fprintf(&row, " (×%d, reopened)", g.count)
		}
		row.WriteString("\n")
		writeDigestTriageLines(&row, g.latest, evidence[g.latest.ID])
		if sb.Len()+row.Len() > discordMaxDescription-120 {
			fmt.Fprintf(sb, "• _… and %d more conditions_\n", len(order)-i)
			return
		}
		sb.WriteString(row.String())
	}
}

func writeDigestTriageLines(sb *strings.Builder, inc models.Incident, evList []models.Evidence) {
	cause, actions, evidence := triageFindings(evList)
	for _, finding := range evidence {
		if finding.Type == "fact" && strings.TrimSpace(finding.Content) != "" {
			fmt.Fprintf(sb, "  %s%s\n", clipSentence(finding.Content, digestObservationLimit), evidenceSourceSuffix(finding))
			break
		}
	}
	switch {
	case cause == nil:
		sb.WriteString("  ❓ Cause unestablished.\n")
	case cause.Type == "unknown":
		fmt.Fprintf(sb, "  ❓ %s\n", clipSentence(cause.Content, digestCauseLimit))
	case cause.Type == "hypothesis":
		fmt.Fprintf(sb, "  💭 Possible cause (%0.f%% confidence) · %s\n",
			cause.Confidence*100, clipSentence(cause.Content, digestCauseLimit))
	default:
		fmt.Fprintf(sb, "  🎯 Likely cause · %s\n", clipSentence(cause.Content, digestCauseLimit))
	}
	fmt.Fprintf(sb, "  🛠 **Next check** · %s\n", clipSentence(incidentNextCheck(inc, actions), digestActionLimit))
}

// clipSentence shortens text to at most limit runes, cutting at a word
// boundary so the result does not end mid-token.
func clipSentence(s string, limit int) string {
	flat := plainTypography(strings.Join(strings.Fields(s), " "))
	if len([]rune(flat)) <= limit {
		return truncateRunes(escapeDiscordMarkdown(flat), limit)
	}
	runes := []rune(flat)
	cut := string(runes[:limit])
	if idx := strings.LastIndex(cut, " "); idx > limit/2 {
		cut = cut[:idx]
	}
	return truncateRunes(escapeDiscordMarkdown(strings.TrimRight(cut, " ,.;:"))+"…", limit)
}

// plainTypography replaces em and en dashes with plain punctuation.
//
// The investigator is asked not to use them and normalizes its own findings,
// but this is the last place before text reaches a reader, and it also covers
// findings stored before that rule existed. An em dash in a proportional font
// reads as a stray line and is the clearest generated-prose tell there is.
func plainTypography(s string) string {
	if !strings.ContainsAny(s, "—–―") {
		return s
	}
	r := strings.NewReplacer(
		" — ", ", ",
		"— ", ", ",
		" —", ",",
		"—", ",",
		" – ", ", ",
		"– ", ", ",
		" –", ",",
		"–", ",",
		"―", ",",
	)
	out := strings.Join(strings.Fields(r.Replace(s)), " ")
	for strings.Contains(out, ",,") {
		out = strings.ReplaceAll(out, ",,", ",")
	}
	return out
}

// digestRecoveredSection writes recovered incidents grouped by condition.
//
// A busy night produces the same alert repeatedly; listing every occurrence
// buries the one that still needs attention and tells the reader nothing beyond
// the count. Grouping keeps the card scannable and surfaces the pattern.
func digestRecoveredSection(sb *strings.Builder, recovered []models.Incident) {
	if len(recovered) == 0 {
		return
	}

	type group struct {
		title    string
		severity string
		affected []string
		count    int
		total    time.Duration
	}
	var order []string
	groups := make(map[string]*group)

	for _, inc := range recovered {
		// Identity is the condition, not the occurrence.
		key := inc.Title + "\x00" + affectedLabel(inc)
		g, ok := groups[key]
		if !ok {
			g = &group{title: inc.Title, severity: inc.Severity, affected: inc.AffectedServices}
			groups[key] = g
			order = append(order, key)
		}
		g.count++
		g.total += inc.ResolvedAt.Sub(inc.StartedAt)
	}

	fmt.Fprintf(sb, "\n**✅ Recovered**\n")
	for i, key := range order {
		g := groups[key]
		if sb.Len() > discordMaxDescription-120 {
			fmt.Fprintf(sb, "• _… and %d more conditions_\n", len(order)-i)
			return
		}

		line := fmt.Sprintf("• %s **%s** · %s", severityColor(g.severity),
			escapeDiscordMarkdown(g.title), escapeDiscordMarkdown(strings.Join(g.affected, ", ")))
		if len(g.affected) == 0 {
			line = fmt.Sprintf("• %s **%s**", severityColor(g.severity), escapeDiscordMarkdown(g.title))
		}
		if g.count > 1 {
			// Average is the honest figure: one long outage and several short
			// ones are not the same story, and a total would hide that.
			avg := (g.total / time.Duration(g.count)).Round(time.Second)
			fmt.Fprintf(sb, "%s ×%d · ~%s each\n", line, g.count, avg)
		} else {
			fmt.Fprintf(sb, "%s · %s\n", line, g.total.Round(time.Second))
		}
	}
}

// splitByStatus partitions incidents into those still needing attention and
// those already recovered, each sorted for reading: most severe first among the
// open ones, most recent first among the recovered.
func splitByStatus(incidents []models.Incident) (open, recovered []models.Incident) {
	for _, inc := range incidents {
		switch inc.Status {
		case "open", "investigating":
			open = append(open, inc)
		case "resolved":
			recovered = append(recovered, inc)
		}
	}
	sort.SliceStable(open, func(i, j int) bool {
		if a, b := severityRank(open[i].Severity), severityRank(open[j].Severity); a != b {
			return a > b
		}
		if !open[i].StartedAt.Equal(open[j].StartedAt) {
			return open[i].StartedAt.Before(open[j].StartedAt)
		}
		return open[i].ID < open[j].ID
	})
	sort.SliceStable(recovered, func(i, j int) bool {
		if !recovered[i].ResolvedAt.Equal(recovered[j].ResolvedAt) {
			return recovered[i].ResolvedAt.After(recovered[j].ResolvedAt)
		}
		return recovered[i].ID < recovered[j].ID
	})
	return open, recovered
}

// buildSingleIncidentEmbed renders a one-incident report as a card built for
// someone who has just been paged.
//
// The order is deliberate: what is broken, the likely cause, what to do about
// it, then the supporting evidence. Report-generator metadata (availability for
// the period, incident counts) is omitted — during a single incident it says
// nothing about the incident, and "Availability: 100.00%" on a card about a
// critical outage actively misleads.
func (r *Reporter) buildSingleIncidentEmbed(report models.Report, inc models.Incident, evList []models.Evidence, inclusionReason string) discordEmbed {
	embed := buildIncidentEmbed(report, inc, evList, inclusionReason)
	headline := truncateRunes(r.incidentHeadline(inc, report, evList), 500)
	embed.Description = truncateRunes(headline+"\n"+embed.Description, discordMaxDescription)
	// The headline above already states what is affected, how severe it is and
	// how long it has been down, so those fields would repeat it in a second
	// block below the findings. Keep only what the headline cannot carry:
	// concrete target entity, exact timestamps and the incident ID.
	embed.Fields = onlyFields(embed.Fields, "Target", "Started", "Latest event", "Resolved", "Downtime", "Incident ID")
	embed.Footer = reportFooter(report)
	embed.Timestamp = report.GeneratedAt.UTC().Format(time.RFC3339)
	return embed
}

// onlyFields keeps the named fields, preserving their original order and
// skipping any that are absent.
func onlyFields(fields []discordEmbedField, keep ...string) []discordEmbedField {
	if len(fields) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(keep))
	for _, name := range keep {
		allowed[name] = struct{}{}
	}
	kept := make([]discordEmbedField, 0, len(keep))
	for _, f := range fields {
		if _, ok := allowed[f.Name]; ok {
			kept = append(kept, f)
		}
	}
	return kept
}

// incidentHeadline renders the first thing an on-call reader needs: what broke,
// where, how bad, and whether it is still broken.
//
// One line, because it is a glance, not a paragraph: the fields below the
// description already carry the exact timestamps and the incident ID for anyone
// who needs to look further.
func (r *Reporter) incidentHeadline(inc models.Incident, report models.Report, evList []models.Evidence) string {
	parts := []string{severityColor(inc.Severity) + " **" + escapeDiscordMarkdown(inc.Title) + "**"}
	if inc.Target != "" && inc.Target != affectedLabel(inc) && affectedLabel(inc) != "" {
		parts = append(parts, "on **"+escapeDiscordMarkdown(inc.Target)+"** ("+escapeDiscordMarkdown(affectedLabel(inc))+")")
	} else if inc.Target != "" {
		parts = append(parts, "on **"+escapeDiscordMarkdown(inc.Target)+"**")
	} else if affected := affectedLabel(inc); affected != "" {
		parts = append(parts, "on **"+escapeDiscordMarkdown(affected)+"**")
	}
	// The severity word, not only the badge colour: a colour is the only
	// carrier of "critical" otherwise, which is invisible to a colour-blind
	// reader and ambiguous to everyone skimming.
	if inc.Severity != "" {
		parts = append(parts, "· "+strings.ToUpper(escapeDiscordMarkdown(inc.Severity)))
	}
	if inc.Environment != "" {
		parts = append(parts, "("+escapeDiscordMarkdown(inc.Environment)+")")
	}

	var state string
	if inc.ResolvedAt.IsZero() {
		conflict := false
		for _, ev := range evList {
			if ev.SourceDetail == "incident-state reconciliation" {
				conflict = true
				break
			}
		}
		if conflict {
			state = fmt.Sprintf("⚠️ Incident state may be stale after %s; current telemetry reports recovery",
				formatElapsed(report.GeneratedAt.Sub(inc.StartedAt)))
		} else if checked := observedAlertState(evList); checked != "" {
			state = fmt.Sprintf("%s %s", statusColor(inc.Status), checked)
		} else {
			state = fmt.Sprintf("%s Incident open for %s",
				statusColor(inc.Status), formatElapsed(report.GeneratedAt.Sub(inc.StartedAt)))
		}
	} else {
		state = fmt.Sprintf("%s Recovered after %s",
			statusColor(inc.Status), formatElapsed(inc.ResolvedAt.Sub(inc.StartedAt)))
	}

	return strings.Join(parts, " ") + "\n" + state + "\n"
}

func observedAlertState(evidence []models.Evidence) string {
	const prefix = "The authoritative alert source reports the exact condition instance as "
	for _, ev := range evidence {
		if ev.Type != "fact" || ev.Source != "alert" || !strings.HasPrefix(ev.SourceDetail, "condition evaluator=") {
			continue
		}
		checked, ok := strings.CutPrefix(ev.Content, prefix)
		if !ok {
			continue
		}
		state, at, ok := strings.Cut(strings.TrimSuffix(checked, "."), " at ")
		if ok && at != "" && (state == "firing" || state == "pending" || state == "normal") {
			return fmt.Sprintf("Alert %s when checked at %s", state, escapeDiscordMarkdown(at))
		}
	}
	return ""
}

// formatElapsed renders a duration the way an on-call reader says it: "4m12s",
// "52m", "2h05m", "1d3h". Seconds are shown only while they still matter — a
// freshly paged incident — and dropped once the unit above is the whole story,
// because "52m00s" reads like a timer rather than a duration.
func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		if d%time.Minute == 0 {
			return fmt.Sprintf("%dm", int(d.Minutes()))
		}
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		if d%time.Hour == 0 {
			return fmt.Sprintf("%dh", int(d.Hours()))
		}
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// triageFindings splits evidence into what an on-call reader needs, in reading
// order: the most probable cause, the suggested actions, and the rest of the
// evidence. The single highest-confidence likely_cause leads; a hypothesis is
// used only when the investigation reached no likely cause, and is labelled as
// such by its own type line.
func triageFindings(evList []models.Evidence) (cause *models.Evidence, actions, evidence []models.Evidence) {
	var likely, hypotheses, unknownCauses []models.Evidence
	for i := range evList {
		ev := evList[i]
		switch ev.Type {
		case evidenceTypeRecommendation:
			actions = append(actions, ev)
		case "likely_cause":
			likely = append(likely, ev)
		case "hypothesis":
			hypotheses = append(hypotheses, ev)
		case "unknown":
			if ev.SourceDetail == "causal-verdict enforcement" || strings.HasPrefix(strings.ToLower(ev.Content), "root cause") {
				unknownCauses = append(unknownCauses, ev)
			} else {
				evidence = append(evidence, ev)
			}
		default:
			evidence = append(evidence, ev)
		}
	}

	switch {
	case len(likely) > 0:
		best := mostConfident(likely)
		cause = &best
		evidence = append(evidence, remaining(likely, best)...)
	case len(hypotheses) > 0:
		best := mostConfident(hypotheses)
		cause = &best
		evidence = append(evidence, remaining(hypotheses, best)...)
	case len(unknownCauses) > 0:
		best := unknownCauses[0]
		cause = &best
	}
	return cause, actions, evidence
}

// mostConfident returns the highest-confidence finding, keeping input order for
// ties so the card is deterministic.
func mostConfident(list []models.Evidence) models.Evidence {
	best := list[0]
	for _, ev := range list[1:] {
		if ev.Confidence > best.Confidence {
			best = ev
		}
	}
	return best
}

// remaining returns every finding except the one already surfaced as the cause.
func remaining(list []models.Evidence, used models.Evidence) []models.Evidence {
	out := make([]models.Evidence, 0, len(list)-1)
	skipped := false
	for _, ev := range list {
		if !skipped && ev.ID == used.ID && ev.Content == used.Content {
			skipped = true
			continue
		}
		out = append(out, ev)
	}
	return out
}

// buildSummaryEmbed renders the report headline, availability, and counts.
func (r *Reporter) buildSummaryEmbed(report models.Report, incidents []models.Incident) discordEmbed {
	needsAttention, _ := countIncidentStatuses(incidents)

	title := "📅 Daily Infrastructure Report"
	if report.ReportType != "daily" {
		title = "🚨 Incident Report"
	}

	// Red when anything needs attention, green when everything recovered.
	color := discordColorResolved
	if needsAttention > 0 {
		color = discordColorCritical
	}

	return discordEmbed{
		Title:       truncateRunes(title, discordMaxTitle),
		Description: truncateRunes(r.reportHeader(report, incidents), discordMaxDescription),
		Color:       color,
		Footer:      reportFooter(report),
		Timestamp:   report.GeneratedAt.UTC().Format(time.RFC3339),
	}
}

// reportHeader renders the lines that describe the report itself: availability,
// incident counts, and the period covered.
func (r *Reporter) reportHeader(report models.Report, incidents []models.Incident) string {
	needsAttention, resolvedCount := countIncidentStatuses(incidents)

	periodStart := report.PeriodStart.In(loadLocation(report.Timezone)).Format("2006-01-02 15:04 MST")
	periodEnd := report.PeriodEnd.In(loadLocation(report.Timezone)).Format("2006-01-02 15:04 MST")

	return strings.Join([]string{
		fmt.Sprintf("**Incidents:** %d total · **%d** need attention · **%d** resolved",
			len(incidents), needsAttention, resolvedCount),
		"",
		fmt.Sprintf("🕒 %s → %s", periodStart, periodEnd),
	}, "\n")
}

// reportFooter records which template produced the report and when.
func reportFooter(report models.Report) *discordEmbedFooter {
	loc := loadLocation(report.Timezone)
	return &discordEmbedFooter{
		Text: truncateRunes(fmt.Sprintf("Template: %s · Generated: %s",
			report.TemplateVersion,
			report.GeneratedAt.In(loc).Format("2006-01-02 15:04:05 MST")), discordMaxFooter),
	}
}

// incidentAlertContextBlock renders the source alert's annotations for a
// report card. The report's findings explain the cause; this block preserves
// what the rule itself reported, which is the only context available when the
// investigation is incomplete or still running.
func incidentAlertContextBlock(inc models.Incident) string {
	var sb strings.Builder
	if summary := strings.TrimSpace(inc.AlertSummary); summary != "" {
		sb.WriteString("**" + escapeDiscordMarkdown(summary) + "**")
	}
	if description := strings.TrimSpace(inc.AlertDescription); description != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(escapeDiscordMarkdown(description))
	}
	if value := strings.TrimSpace(inc.AlertValue); value != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("**Value:** " + escapeDiscordMarkdown(value))
	}
	subject := alertSubject{Target: inc.Target, Labels: inc.AlertLabels}
	if labels := subject.contextLabelLine(); labels != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(labels)
	}
	if links := subject.linksLineFor(inc.AlertSourceURL, inc.AlertSilenceURL); links != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(links)
	}
	return sb.String()
}

// linksLineFor is linksLine with explicit URLs, for models that are not an
// alertSubject (report incidents).
func (s alertSubject) linksLineFor(sourceURL, silenceURL string) string {
	copy := s
	copy.SourceURL = sourceURL
	copy.SilenceURL = silenceURL
	return copy.linksLine()
}

// buildIncidentEmbed renders one incident as a bordered card: colored left bar,
// status in the title, bold metadata fields, and the investigation findings.
func buildIncidentEmbed(report models.Report, inc models.Incident, evList []models.Evidence, inclusionReason string) discordEmbed {
	loc := loadLocation(report.Timezone)

	// The report name leads the title. A bare "✅ RAM" was indistinguishable
	// from an immediate alert card, which made a daily report containing a
	// `warning` incident look like a warning alert that had bypassed the
	// HIGH_SEVERITY_THRESHOLD gate. The gate was working; the card just never
	// said where it came from. Status stays in the Status field and the bar
	// colour, so the title is free to carry provenance.
	title := fmt.Sprintf("%s · %s", reportLabel(report), escapeDiscordMarkdown(inc.Title))
	if inc.Target != "" {
		title += " • " + escapeDiscordMarkdown(inc.Target)
	}

	// Only fields that carry information are shown. A field reading "unknown"
	// looks like a fact the investigation established; the truth is that the
	// source never supplied it, and an on-call reader should not have to
	// distinguish the two while triaging.
	fields := []discordEmbedField{
		{Name: "Status", Value: fmt.Sprintf("%s %s%s", statusColor(inc.Status), inc.Status, inclusionReasonLabel(inclusionReason)), Inline: true},
		{Name: "Severity", Value: fmt.Sprintf("%s %s", severityColor(inc.Severity), inc.Severity), Inline: true},
	}
	if environment := inc.Environment; environment != "" {
		fields = append(fields, discordEmbedField{Name: "Environment", Value: environment, Inline: true})
	}
	if inc.Target != "" {
		fields = append(fields, discordEmbedField{Name: "Target", Value: escapeDiscordMarkdown(inc.Target), Inline: true})
	}
	fields = append(fields, discordEmbedField{Name: "Affected", Value: affectedLabel(inc), Inline: false})

	fields = append(fields, discordEmbedField{
		Name:   "Started",
		Value:  inc.StartedAt.In(loc).Format("2006-01-02 15:04:05 MST"),
		Inline: true,
	})
	if !inc.LastEventAt.IsZero() && !inc.LastEventAt.Equal(inc.StartedAt) && !inc.LastEventAt.Equal(inc.ResolvedAt) {
		fields = append(fields, discordEmbedField{
			Name:   "Latest event",
			Value:  inc.LastEventAt.In(loc).Format("2006-01-02 15:04:05 MST"),
			Inline: true,
		})
	}
	if !inc.ResolvedAt.IsZero() {
		fields = append(fields,
			discordEmbedField{
				Name:   "Resolved",
				Value:  inc.ResolvedAt.In(loc).Format("2006-01-02 15:04:05 MST"),
				Inline: true,
			},
			discordEmbedField{
				Name:   "Downtime",
				Value:  inc.ResolvedAt.Sub(inc.StartedAt).Round(time.Second).String(),
				Inline: true,
			},
		)
	}
	fields = append(fields, discordEmbedField{Name: "Incident ID", Value: fmt.Sprintf("`%s`", inc.ID), Inline: false})

	for i := range fields {
		fields[i].Name = truncateRunes(fields[i].Name, discordMaxFieldName)
		fields[i].Value = truncateRunes(fields[i].Value, discordMaxFieldValue)
	}
	if len(fields) > discordMaxFields {
		fields = fields[:discordMaxFields]
	}

	return discordEmbed{
		Title:       truncateRunes(title, discordMaxTitle),
		Description: truncateRunes(formatIncidentFindings(inc, evList), discordMaxDescription),
		Color:       incidentColor(inc),
		Fields:      fields,
		Footer:      reportFooter(report),
	}
}

// reportLabel names the report an incident card belongs to.
//
// Without it a report card is indistinguishable from an immediate alert card,
// and that caused real confusion: a daily report containing a `warning`
// incident looked like a warning alert that had bypassed the
// HIGH_SEVERITY_THRESHOLD gate. The gate was working — those cards come from
// the scheduled report, which summarizes every incident regardless of
// severity — but nothing on the card said so.
func reportLabel(report models.Report) string {
	if report.ReportType == "daily" {
		return "📅 Daily Report"
	}
	return "🚨 Incident Report"
}

// harnessGapPrefixes are investigation-harness/provider limitations. They are
// real facts about coverage, but rendering each one as a separate "finding"
// turns an honest partial report into a wall of internal diagnostics.
var harnessGapPrefixes = []string{
	"investigation exhausted its turn budget",
	"investigation reached its submission reserve",
	"investigation deadline exceeded",
	"prometheus queries were blocked",
	"prometheus returned no relevant observations",
	"prometheus query failed",
	"prometheus was not queried",
	"prometheus label discovery ran",
	"prometheus query errors prevented",
	"loki target discovery did not validate",
	"loki query was blocked",
	"loki has no log coverage",
	"loki was not queried",
	"loki label discovery ran",
	"loki returned no relevant observations",
	"loki query errors prevented",
	"no loki log entries",
	"investigation ended without a stated conclusion",
	"investigation ended without a substantive conclusion",
	"investigation limited. model provider unavailable",
	"investigation ended because an internal processing error",
	"the model only described",
}

func isHarnessGap(ev models.Evidence) bool {
	if ev.Type != "unknown" {
		return false
	}
	if strings.HasPrefix(ev.SourceDetail, "recorded query coverage") {
		return true
	}
	lowered := strings.ToLower(strings.TrimSpace(ev.Content))
	for _, prefix := range harnessGapPrefixes {
		if strings.HasPrefix(lowered, prefix) {
			return true
		}
	}
	return false
}

// summarizeHarnessGaps collapses coverage limitations into at most two
// reader-facing sentences. The exact provider internals stay in the stored
// evidence; the card says what the reader needs to know instead.
func summarizeHarnessGaps(gaps []models.Evidence) string {
	hasLoki, hasPrometheus, hasModel := false, false, false
	for _, gap := range gaps {
		lowered := strings.ToLower(gap.Content)
		switch {
		case gap.Source == "loki" || strings.HasPrefix(lowered, "loki") || strings.HasPrefix(lowered, "no loki"):
			hasLoki = true
		case gap.Source == "prometheus" || strings.HasPrefix(lowered, "prometheus"):
			hasPrometheus = true
		case gap.SourceDetail == "llm_provider_unavailable" || strings.Contains(lowered, "model provider unavailable"):
			hasModel = true
		}
	}
	var parts []string
	if hasPrometheus {
		parts = append(parts, "Prometheus had no relevant observation in the incident window.")
	}
	if hasLoki {
		parts = append(parts, "Logs were unavailable for this subject.")
	}
	if len(parts) == 0 {
		if hasModel {
			return "The model was unavailable for the write-up."
		}
		return "The investigation did not finish gathering evidence."
	}
	return strings.Join(parts, " ")
}

func formatIncidentFindings(inc models.Incident, evList []models.Evidence) string {
	cause, actions, evidence := triageFindings(evList)
	var facts, gaps, harnessGaps []models.Evidence
	for _, ev := range evidence {
		switch {
		case isHarnessGap(ev):
			harnessGaps = append(harnessGaps, ev)
		case ev.Type == "unknown":
			gaps = append(gaps, ev)
		case ev.Type == "fact" && strings.TrimSpace(ev.Content) != "":
			facts = append(facts, ev)
		}
	}
	var sb strings.Builder
	sb.WriteString("**What we know**\n")
	if context := incidentAlertContextBlock(inc); context != "" {
		sb.WriteString(truncateRunes(context, 700) + "\n")
	}
	if len(facts) == 0 && strings.TrimSpace(inc.AlertSummary+inc.AlertDescription+inc.AlertValue) == "" {
		fmt.Fprintf(&sb, "The alert source reported %s.\n", clipSentence(inc.Title, cardEvidenceLimit))
	}
	if len(facts) > 0 {
		fmt.Fprintf(&sb, "%s%s\n", clipSentence(facts[0].Content, cardEvidenceLimit), evidenceSourceSuffix(facts[0]))
	}
	if cause != nil && cause.Type != "unknown" {
		if cause.Type == "hypothesis" {
			fmt.Fprintf(&sb, "\n**Possible cause** _(hypothesis, %.0f%% confidence)_\n", cause.Confidence*100)
		} else {
			sb.WriteString("\n**Likely cause**\n")
		}
		fmt.Fprintf(&sb, "%s%s\n", clipSentence(cause.Content, cardCauseLimit), evidenceSourceSuffix(*cause))
	}
	sb.WriteString("\n**What is not established**\n")
	switch {
	case cause == nil:
		sb.WriteString("The causal mechanism is unestablished.\n")
	case cause.Type == "unknown":
		fmt.Fprintf(&sb, "%s\n", clipSentence(cause.Content, cardEvidenceLimit))
	default:
		sb.WriteString("The proposed mechanism still needs confirmation.\n")
	}
	if len(harnessGaps) > 0 {
		fmt.Fprintf(&sb, "**Investigation incomplete** · %s\n", summarizeHarnessGaps(harnessGaps))
	} else if len(evList) == 0 {
		sb.WriteString("**Investigation incomplete** · No investigation evidence was available.\n")
	}
	if len(gaps) > 0 {
		gap := gaps[0]
		fmt.Fprintf(&sb, "• %s%s\n", clipSentence(gap.Content, cardEvidenceLimit), evidenceSourceSuffix(gap))
	}
	fmt.Fprintf(&sb, "\n**Next check**\n%s\n", clipSentence(incidentNextCheck(inc, actions), cardActionLimit))
	if len(facts) > 1 {
		sb.WriteString("\n**Supporting evidence**\n")
		for _, fact := range facts[1:] {
			fmt.Fprintf(&sb, "• %s%s\n", clipSentence(fact.Content, cardEvidenceLimit), evidenceSourceSuffix(fact))
		}
	}
	return sb.String()
}

func incidentNextCheck(inc models.Incident, actions []models.Evidence) string {
	for _, action := range actions {
		if strings.TrimSpace(action.Content) != "" {
			return action.Content
		}
	}
	target := inc.Target
	if target == "" {
		target = affectedLabel(inc)
	}
	if target == "" {
		target = inc.Title
	}
	return fmt.Sprintf("Inspect the source rule evaluation for %s at the incident onset and check which signal triggered it.", target)
}

// incidentColor picks the left-bar color: green once resolved, otherwise the
// severity's color so the worst incidents stand out first.
func incidentColor(inc models.Incident) int {
	if inc.Status == "resolved" {
		return discordColorResolved
	}
	switch strings.ToLower(inc.Severity) {
	case "critical":
		return discordColorCritical
	case "high":
		return discordColorHigh
	case "warning":
		return discordColorWarning
	case "info":
		return discordColorInfo
	default:
		return discordColorNeutral
	}
}

// loadReportIncidents returns the report's incidents plus their inclusion
// reasons, ordered unresolved-first then by start time.
func (r *Reporter) loadReportIncidents(ctx context.Context, reportID string) ([]models.Incident, map[string]string, error) {
	const query = `
		SELECT ri.incident_id, ri.inclusion_reason
		FROM report_incidents ri
		WHERE ri.report_id = $1
	`

	rows, err := r.db.QueryContext(ctx, query, reportID)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			log.Error().Err(closeErr).Msg("Failed to close rows")
		}
	}()

	var ids []string
	reasons := make(map[string]string)
	for rows.Next() {
		var id, reason string
		if err = rows.Scan(&id, &reason); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		reasons[id] = reason
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}

	incidents, err := r.getIncidentsByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}

	// Present incidents that need attention first, then most recent.
	unresolved := make([]models.Incident, 0, len(incidents))
	resolved := make([]models.Incident, 0, len(incidents))
	for _, inc := range incidents {
		if inc.Status == "resolved" {
			resolved = append(resolved, inc)
			continue
		}
		unresolved = append(unresolved, inc)
	}

	return append(unresolved, resolved...), reasons, nil
}

// truncateRunes shortens s to at most limit characters (not bytes), appending
// an ellipsis when it had to cut. Discord counts characters, so a byte-based
// cut could still exceed the limit or split a multi-byte character.
func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	if limit <= 1 {
		return string(runes[:limit])
	}
	return string(runes[:limit-1]) + "…"
}

// alertSubject is the identity of what an alert is about. It exists so the
// firing and resolved cards describe the subject identically — the same alert
// must not read differently depending on whether it just fired or recovered.
type alertSubject struct {
	Title       string
	Severity    string
	Environment string
	Services    string
	Target      string
	Job         string
	StartedAt   time.Time
	// Summary, Description and AlertValue are the source alert's annotations:
	// what the rule observed. They are what makes a card actionable when the
	// alert name alone says only which condition fired.
	Summary     string
	Description string
	AlertValue  string
	SourceURL   string
	SilenceURL  string
	// Labels are the source labels around the subject, already stripped of
	// routing/identity plumbing by ingest.
	Labels map[string]string
	// AlertKey is the dedup key backing the one-shot claim. It is the only
	// stable identifier available at alert time, so it links the firing page,
	// the resolved page, and the follow-up report.
	AlertKey string
	// PriorOccurrences is how many times this same condition (environment +
	// affected entity + alert name) started in the 24h before this one. Zero
	// means this is the first time today; a high number means the reader is
	// looking at a chronic problem, which changes what they should do next.
	PriorOccurrences int
}

// fields renders the identity block shared by the firing and resolved cards.
//
// "What is down" is answered by whichever of these the source actually
// provides. Grafana's default alerting payload names no service at all: it
// carries the target (`instance`) and the scrape job (`job`). Rendering only
// "Services" left those alerts reading "Services: grafana" — the sender, not
// the subject — which is why the target and job are shown first.
func (s alertSubject) fields() []discordEmbedField {
	return append(s.identityFields(), s.contextFields()...)
}

// identityFields are the inline three-column grid: what, where, how bad, when.
func (s alertSubject) identityFields() []discordEmbedField {
	fields := []discordEmbedField{
		{Name: "Severity", Value: fmt.Sprintf("%s %s", severityColor(s.Severity), s.Severity), Inline: true},
		{Name: "Environment", Value: orUnknown(s.Environment), Inline: true},
	}
	// Target, job and service values are machine identifiers — `docker_cadvisor`,
	// `system_node` — so they need the same escaping as evidence text: Discord
	// reads a bare underscore as an italic delimiter and drops it.
	if s.Target != "" {
		fields = append(fields, discordEmbedField{Name: "Target", Value: escapeDiscordMarkdown(s.Target), Inline: true})
	}
	if s.Job != "" {
		fields = append(fields, discordEmbedField{Name: "Job", Value: escapeDiscordMarkdown(s.Job), Inline: true})
	}
	// Only show Services when it says something the target does not: sources
	// that name no service leave it empty, and ingest derives it from the
	// target otherwise, so repeating it would be noise.
	if s.Services != "" && s.Services != s.Target {
		fields = append(fields, discordEmbedField{Name: "Services", Value: escapeDiscordMarkdown(s.Services), Inline: true})
	}
	if s.AlertValue != "" {
		fields = append(fields, discordEmbedField{Name: "Value", Value: escapeDiscordMarkdown(s.AlertValue), Inline: true})
	}
	if !s.StartedAt.IsZero() {
		fields = append(fields, discordEmbedField{
			Name:   "Started",
			Value:  s.StartedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
			Inline: true,
		})
	}
	return fields
}

// contextFields are the full-width blocks that follow the inline grid.
func (s alertSubject) contextFields() []discordEmbedField {
	var fields []discordEmbedField
	if labels := s.contextLabelLine(); labels != "" {
		fields = append(fields, discordEmbedField{Name: "Context", Value: labels, Inline: false})
	}
	if links := s.linksLine(); links != "" {
		fields = append(fields, discordEmbedField{Name: "Links", Value: links, Inline: false})
	}
	return fields
}

// how many source labels an alert card shows. The full label set is in the
// stored event; the card needs the context that identifies the workload, not
// every routing label.
const alertLabelDisplayLimit = 12

// alertLabelOrder puts the labels a reader scans for first. The rest follow
// alphabetically, so a label nobody anticipated still appears.
var alertLabelOrder = []string{
	"domain", "component", "owner", "cluster",
	"namespace", "pod", "node", "device", "database",
	"team", "region", "zone",
}

// contextLabelLine renders the alert's subject labels as one compact line.
//
// Values already shown as Target/Job are omitted: `instance=postgres-0` beside
// "Target: postgres-0" is width without information. Alert plumbing
// (`actionable=true`, `grafana_folder`) is dropped at ingest.
func (s alertSubject) contextLabelLine() string {
	keys := s.contextLabelKeys()
	if len(keys) == 0 {
		return ""
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, escapeDiscordMarkdown(key)+"="+escapeDiscordMarkdown(strings.TrimSpace(s.Labels[key])))
	}
	return strings.Join(parts, " · ")
}

// plainContextLabelLine is the text-channel form: no Discord escaping, because
// Telegram and email render the backslashes literally.
func (s alertSubject) plainContextLabelLine() string {
	keys := s.contextLabelKeys()
	if len(keys) == 0 {
		return ""
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+strings.TrimSpace(s.Labels[key]))
	}
	return strings.Join(parts, " · ")
}

// alertPlumbingLabels describe the alert or its routing, not the thing it is
// about. They are dropped from the context line: `actionable=true`,
// `grafana_folder=Storage` and `ref_id=A` do not help anyone triage.
var alertPlumbingLabels = map[string]struct{}{
	"alertname": {}, "rulename": {}, "rule_uid": {}, "ruleuid": {},
	"grafana_folder": {}, "send_to_pamawas": {}, "severity": {},
	"__name__": {}, "__alert_rule_uid__": {}, "__alert_rule_namespace_uid__": {},
	"fingerprint": {}, "grafana_fingerprint": {}, "orgid": {}, "receiver": {},
	"state": {}, "status": {}, "datasource": {}, "datasource_uid": {},
	"actionable": {}, "dashboard": {}, "panel": {}, "contactpoint": {},
	"group": {}, "version": {}, "ref_id": {}, "uid": {},
}

// alertProducerLabels identify the exporter that produced the metric, not the
// workload it is about. They are only dropped when the alert also carries a
// more specific subject label (see alertSpecificSubjectLabels): `instance` and
// `job` are the subject on a node or scrape-target alert, but they name
// kube-state-metrics on a pod alert.
var alertProducerLabels = map[string]struct{}{
	"instance": {}, "job": {}, "target": {},
	"service": {}, "service_name": {}, "app": {},
	"app_kubernetes_io_name": {}, "app_kubernetes_io_component": {},
	"app_kubernetes_io_version": {}, "application": {},
}

// alertSpecificSubjectLabels name a subject more specific than the scrape
// target: a pod, a Ceph daemon or pool, a database, a replica, an HPA, a
// certificate, a Proxmox/MikroTik/Ubiquiti device. When one is present,
// producer labels are upstream identity and are omitted.
//
// The list mirrors the subject labels the fleet's alert rules actually carry.
// A label nobody anticipated still renders: production labels are only hidden
// when one of these is present, so an unknown shape loses nothing.
var alertSpecificSubjectLabels = []string{
	"pod", "container", "container_name",
	"ceph_daemon", "pool_id",
	"datname", "database", "db",
	"master_host",
	"horizontalpodautoscaler", "deployment", "image",
	"name", "filepath",
	"routerboard_name", "ubntStaName", "ubntStaMac",
	"id",
}

// contextLabelKeys orders the labels a reader scans for first, then adds the
// rest alphabetically so an unanticipated label still appears.
func (s alertSubject) contextLabelKeys() []string {
	if len(s.Labels) == 0 {
		return nil
	}
	hasSpecificSubject := s.hasSpecificSubject()
	keys := make([]string, 0, len(s.Labels))
	seen := make(map[string]struct{}, len(s.Labels))
	add := func(key string) {
		if !s.showContextLabel(key, hasSpecificSubject) {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	for _, key := range alertLabelOrder {
		add(key)
	}
	rest := make([]string, 0, len(s.Labels))
	for key := range s.Labels {
		if _, ok := seen[key]; ok {
			continue
		}
		rest = append(rest, key)
	}
	sort.Strings(rest)
	for _, key := range rest {
		add(key)
	}
	if len(keys) > alertLabelDisplayLimit {
		keys = keys[:alertLabelDisplayLimit]
	}
	return keys
}

// hasSpecificSubject reports whether the alert names something more specific
// than a scrape target.
func (s alertSubject) hasSpecificSubject() bool {
	for _, key := range alertSpecificSubjectLabels {
		if strings.TrimSpace(s.Labels[key]) != "" {
			return true
		}
	}
	return false
}

// showContextLabel decides whether one label belongs on the card.
func (s alertSubject) showContextLabel(key string, hasSpecificSubject bool) bool {
	if _, plumbing := alertPlumbingLabels[key]; plumbing {
		return false
	}
	value := strings.TrimSpace(s.Labels[key])
	if value == "" || value == s.Target || value == s.Job {
		return false
	}
	if _, producer := alertProducerLabels[key]; producer && hasSpecificSubject {
		return false
	}
	return true
}

// linksLine renders the source and silence links when the source supplied
// them. Both are actions, not decoration: one opens the rule, the other stops
// the noise.
func (s alertSubject) linksLine() string {
	var parts []string
	if link := safeLink(s.SourceURL); link != "" {
		parts = append(parts, "[Open alert source]("+link+")")
	}
	if link := safeLink(s.SilenceURL); link != "" {
		parts = append(parts, "[Silence]("+link+")")
	}
	return strings.Join(parts, " · ")
}

// safeLink admits only absolute http(s) URLs. Annotation-derived links are
// untrusted input; an embedded `)` or control character must not break out of
// Discord's link syntax.
func safeLink(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return ""
	}
	// Parentheses delimit Discord's link target, so percent-encode any that the
	// URL itself carries.
	return strings.NewReplacer("(", "%28", ")", "%29", " ", "%20").Replace(parsed.String())
}

// alertContextBlock renders the source alert's summary and description as the
// lead of a notification. It returns "" when the source supplied neither, so
// callers can fall back to their own explanation.
func (s alertSubject) alertContextBlock() string {
	var sb strings.Builder
	if summary := strings.TrimSpace(s.Summary); summary != "" {
		sb.WriteString("**" + escapeDiscordMarkdown(summary) + "**")
	}
	if description := strings.TrimSpace(s.Description); description != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(escapeDiscordMarkdown(description))
	}
	return sb.String()
}

// trimAlertFields applies Discord's field limits to every field.
func trimAlertFields(fields []discordEmbedField) []discordEmbedField {
	for i := range fields {
		fields[i].Name = truncateRunes(fields[i].Name, discordMaxFieldName)
		fields[i].Value = truncateRunes(fields[i].Value, discordMaxFieldValue)
	}
	return fields
}

// recurrenceLine states how often this condition has recurred in the last 24h.
//
// It is the one piece of history that changes an on-call reader's decision: a
// first occurrence is something to watch, a sixth tells them the last five were
// never really fixed. Returns "" when there is no history to report.
func (s alertSubject) recurrenceLine() string {
	if s.PriorOccurrences <= 0 {
		return ""
	}
	return fmt.Sprintf("🔁 **%s occurrence** in the last 24h. This condition keeps recurring.",
		ordinal(s.PriorOccurrences+1))
}

// ordinal renders 1 -> "1st", 2 -> "2nd", 22 -> "22nd".
func ordinal(n int) string {
	suffix := "th"
	// 11, 12 and 13 take "th" despite their last digit.
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// buildAlertEmbed renders the immediate high-severity alert as a card.
//
// This is the firing notification: it carries the subject's identity and says
// the investigation will follow up. The follow-up report arrives later as its
// own cards with the findings.
func buildAlertEmbed(subject alertSubject) discordEmbed {
	fields := subject.identityFields()
	// "Firing for" is the urgency signal: a 30-second blip and a 40-minute
	// outage read identically from a start timestamp alone, and the reader
	// would have to subtract it from the clock to find out which this is.
	// It stays in the inline grid, before the full-width context blocks.
	if !subject.StartedAt.IsZero() {
		fields = append(fields, discordEmbedField{
			Name:   "Firing for",
			Value:  time.Since(subject.StartedAt).Round(time.Second).String(),
			Inline: true,
		})
	}
	fields = append(fields, subject.contextFields()...)
	fields = trimAlertFields(fields)

	// The source's own summary and description lead the card: they answer
	// "what actually happened", which the alert name does not. When the source
	// supplies neither, the card still states what the system is doing next.
	description := subject.alertContextBlock()
	if description != "" {
		description += "\n\n"
	}
	description += "🔍 Investigation starts automatically once the incident is correlated. Findings follow as a separate report."
	if recurrence := subject.recurrenceLine(); recurrence != "" {
		description = recurrence + "\n\n" + description
	}

	title := "🚨 Firing • " + escapeDiscordMarkdown(subject.Title)
	if subject.Target != "" {
		title += " • " + escapeDiscordMarkdown(subject.Target)
	}

	return discordEmbed{
		Title:       truncateRunes(title, discordMaxTitle),
		Description: truncateRunes(description, discordMaxDescription),
		Color:       severityEmbedColor(subject.Severity),
		Fields:      fields,
		Footer:      alertFooter(subject.AlertKey),
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
}

// alertFooter records the alert's correlation key. No incident exists yet when
// an alert fires, so this key is what lets the follow-up report be matched to
// the page that started it.
func alertFooter(alertKey string) *discordEmbedFooter {
	if alertKey == "" {
		return nil
	}
	return &discordEmbedFooter{
		Text: truncateRunes("Alert key: "+alertKey, discordMaxFooter),
	}
}

func formatVerdict(verdict string) string {
	switch strings.ToLower(strings.TrimSpace(verdict)) {
	case "still_down":
		return "Still Down"
	case "recovered":
		return "Recovered"
	case "inconclusive":
		return "Inconclusive"
	default:
		return verdict
	}
}

// buildVerifyEmbed renders a stale-incident verification outcome as a card.
//
// This is the "why" behind a close-or-keep-open decision. The correlator ran a
// verification because an incident went silent past INCIDENT_STALE_AFTER; this
// card tells the operator what the evidence said, and therefore why the
// incident was closed (recovered), left open (still down), or left undecided
// because the authoritative condition state was unavailable (inconclusive).
func buildVerifyEmbed(payload models.VerifyReportPayload) discordEmbed {
	description := payload.Reason
	if description == "" {
		description = "No reason was recorded for this verification."
	}

	verdictLabel := formatVerdict(payload.Verdict)

	fields := []discordEmbedField{}
	if payload.Target != "" {
		fields = append(fields, discordEmbedField{Name: "Target", Value: escapeDiscordMarkdown(payload.Target), Inline: true})
	}
	if payload.Severity != "" {
		fields = append(fields, discordEmbedField{Name: "Severity", Value: escapeDiscordMarkdown(payload.Severity), Inline: true})
	}
	if payload.Environment != "" {
		fields = append(fields, discordEmbedField{Name: "Environment", Value: escapeDiscordMarkdown(payload.Environment), Inline: true})
	}
	fields = append(fields, discordEmbedField{Name: "Verdict", Value: verdictLabel, Inline: true})

	// Each finding is one evidence line, so a reader sees the support behind
	// the verdict without scrolling a wall of text.
	var evidence strings.Builder
	for _, f := range payload.Findings {
		line := fmt.Sprintf("• **%s** (%.0f%%) %s", strings.ToUpper(f.Type), f.Confidence*100, clipSentence(f.Content, cardEvidenceLimit))
		if evidence.Len() > 0 {
			evidence.WriteString("\n")
		}
		evidence.WriteString(line)
	}
	if evidence.Len() > 0 {
		fields = append(fields, discordEmbedField{Name: "Evidence", Value: truncateRunes(evidence.String(), discordMaxFieldValue), Inline: false})
	}
	fields = trimAlertFields(fields)

	verdictTitle := "⚠️"
	switch payload.Verdict {
	case "recovered":
		verdictTitle = "✅"
	case "inconclusive":
		verdictTitle = "❓"
	}
	titleStr := fmt.Sprintf("%s Verification: %s • %s", verdictTitle, verdictLabel, payload.Title)
	if payload.Target != "" {
		titleStr += " • " + payload.Target
	}
	title := truncateRunes(
		titleStr,
		discordMaxTitle,
	)

	// Colour follows the verdict, not the severity: a recovered incident is
	// good news and must read green, even when the underlying condition was
	// critical. A still_down card keeps the severity colour — the target is
	// failing again, so the bar should still say how urgent it is.
	color := severityEmbedColor(payload.Severity)
	switch payload.Verdict {
	case "recovered":
		color = discordColorResolved
	case "inconclusive":
		color = discordColorNeutral
	}

	return discordEmbed{
		Title:       escapeDiscordMarkdown(title),
		Description: truncateRunes(description, discordMaxDescription),
		Color:       color,
		Fields:      fields,
		Footer: &discordEmbedFooter{
			Text: truncateRunes("Incident: "+payload.IncidentID, discordMaxFooter),
		},
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
}

// formatVerifyMessage renders a verification outcome for text channels
// (Telegram, email).
func formatVerifyMessage(payload models.VerifyReportPayload) string {
	var sb strings.Builder
	verdictLabel := formatVerdict(payload.Verdict)
	heading := "⚠️ *Verification: Still Down*"
	switch payload.Verdict {
	case "recovered":
		heading = "✅ *Verification: Recovered*"
	case "inconclusive":
		heading = "❓ *Verification: Inconclusive*"
	}
	sb.WriteString(heading + "\n")
	if payload.Title != "" {
		fmt.Fprintf(&sb, "Alert: %s\n", payload.Title)
	}
	if payload.Target != "" {
		fmt.Fprintf(&sb, "Target: %s\n", payload.Target)
	}
	fmt.Fprintf(&sb, "Verdict: %s\n", verdictLabel)
	sb.WriteString("Why: " + payload.Reason + "\n")
	return sb.String()
}

// buildResolvedAlertEmbed renders the alert-resolved message as a card.
//
// The description states the one fact the fields cannot: how long it was out.
// It used to read "The alert has recovered and is no longer firing.", which
// repeated both the ✅ title and the Resolved field without adding anything.
// Downtime is folded into that sentence rather than kept as a seventh field,
// which would wrap alone onto its own row (Discord fits three inline fields per
// row) and made the card look unfinished.
// buildResolvedAlertEmbed renders the alert-resolved message as a card.
//
// The description states the one fact the fields cannot: how long it was out.
// It used to read "The alert has recovered and is no longer firing.", which
// repeated both the ✅ title and the Resolved field without adding anything.
// Downtime is folded into that sentence rather than kept as a seventh field,
// which would wrap alone onto its own row (Discord fits three inline fields per
// row) and made the card look unfinished.
//
// It deliberately reports no cause: the investigation is still running when a
// resolve is announced, and the findings report follows separately. Saying so
// is better than leaving the reader to wonder where the analysis is.
func buildResolvedAlertEmbed(subject alertSubject, resolvedAt time.Time, incidentID string) discordEmbed {
	fields := subject.fields()
	description := "Recovered."
	if !resolvedAt.IsZero() {
		fields = append(fields, discordEmbedField{
			Name:   "Resolved",
			Value:  resolvedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
			Inline: true,
		})
		if !subject.StartedAt.IsZero() {
			description = fmt.Sprintf("Recovered after **%s**.",
				resolvedAt.Sub(subject.StartedAt).Round(time.Second))
		}
	}
	if context := subject.alertContextBlock(); context != "" {
		// A recovery is also read against what the rule reported: "recovered
		// after 5m" says nothing about how bad it was.
		description = context + "\n\n" + description
	}
	if recurrence := subject.recurrenceLine(); recurrence != "" {
		// On a recovery this matters as much as on the page: a condition that
		// has already come back repeatedly is not fixed, whatever this
		// particular recovery looks like.
		description += "\n\n" + recurrence
	}
	// Promise findings only when an incident is linked. Without one we cannot
	// tell "correlation has not run yet" from "none will ever exist", so the
	// card says nothing rather than asserting either.
	if incidentID != "" {
		description += "\n\n🔍 Investigation findings follow in a separate report."
	}
	fields = trimAlertFields(fields)

	title := "✅ Resolved • " + escapeDiscordMarkdown(subject.Title)
	if subject.Target != "" {
		title += " • " + escapeDiscordMarkdown(subject.Target)
	}

	embed := discordEmbed{
		Title:       truncateRunes(title, discordMaxTitle),
		Description: truncateRunes(description, discordMaxDescription),
		Color:       discordColorResolved,
		Fields:      fields,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
	if incidentID != "" {
		embed.Footer = &discordEmbedFooter{
			Text: truncateRunes("Incident: "+incidentID, discordMaxFooter),
		}
	} else {
		// No incident linked yet: keep the alert key so the page can still be
		// matched to the report that follows.
		embed.Footer = alertFooter(subject.AlertKey)
	}
	return embed
}

// severityEmbedColor maps a severity to its embed bar color.
func severityEmbedColor(severity string) int {
	switch strings.ToLower(severity) {
	case "critical":
		return discordColorCritical
	case "high":
		return discordColorHigh
	case "warning":
		return discordColorWarning
	case "info":
		return discordColorInfo
	default:
		return discordColorNeutral
	}
}

// orUnknown returns s, or "unknown" when empty.
func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}
