package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/Pamawas/pamawas-reporter/models"
)

// TestTransientNetworkFailuresAreRetryable pins that transport errors are
// classified by type, not by message. A cluster DNS outage surfaces as
// "lookup discord.com ... server misbehaving" and used to be marked
// failed_terminal on the first attempt, losing the report.
func TestTransientNetworkFailuresAreRetryable(t *testing.T) {
	r := &Reporter{}
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "dns server misbehaving",
			err: &url.Error{Op: "Post", URL: "https://discord.com/api/webhooks/x", Err: &net.DNSError{
				Err: "server misbehaving", Name: "discord.com", IsTemporary: true,
			}},
		},
		{
			name: "dns no such host",
			err:  &net.DNSError{Err: "no such host", Name: "discord.com"},
		},
		{
			name: "dns i/o timeout",
			err:  &net.DNSError{Err: "i/o timeout", Name: "discord.com", IsTimeout: true},
		},
		{
			name: "context deadline",
			err:  context.DeadlineExceeded,
		},
		{
			name: "plain message fallback",
			err:  fmt.Errorf("dial tcp: lookup discord.com on 10.152.183.10:53: server misbehaving"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !r.isRetryableError(tc.err) {
				t.Errorf("%v must be retryable", tc.err)
			}
		})
	}

	if r.isRetryableError(errors.New("400 Bad Request")) {
		t.Error("a 400 is not retryable")
	}
}

// TestCauseVerdictDoesNotRepeatTheHeading pins that the fallback verdict adds
// nothing when it only restates "there is no cause".
func TestCauseVerdictDoesNotRepeatTheHeading(t *testing.T) {
	cases := []struct {
		content string
		want    string
	}{
		{"Root cause unknown.", ""},
		{"Root cause unknown", ""},
		{"  Root cause unknown.  ", ""},
		{"", ""},
		{"Root cause unknown. Investigation limited: model provider unavailable.", "Investigation limited: model provider unavailable."},
		{"No direct observations were available.", "No direct observations were available."},
	}
	for _, tc := range cases {
		if got := causeUnknownReason(tc.content); got != tc.want {
			t.Errorf("causeUnknownReason(%q) = %q, want %q", tc.content, got, tc.want)
		}
	}
}

// TestUnknownCauseWithNoReasonRendersHeadingOnly guards the card rendering.
func TestUnknownCauseWithNoReasonRendersHeadingOnly(t *testing.T) {
	ev := []models.Evidence{{
		Type:    "unknown",
		Content: "Root cause unknown.",
		Source:  "system",
	}}
	out := formatIncidentFindings(models.Incident{Title: "Ceph OSD High Latency"}, ev)
	if !strings.Contains(out, "**Cause not established**") {
		t.Fatalf("heading missing:\n%s", out)
	}
	if strings.Contains(out, "Root cause unknown") {
		t.Errorf("boilerplate verdict survived:\n%s", out)
	}
}
