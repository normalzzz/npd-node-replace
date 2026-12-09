package awspkg

import (
	"strings"
	"testing"
)

func TestSNSSubjectConstruction(t *testing.T) {
	tests := []struct {
		name         string
		reason       string
		wantContains []string
	}{
		{
			name:         "reason reboot-started identifies the start notification",
			reason:       "reboot-started",
			wantContains: []string{"reboot started"},
		},
		{
			name:         "reason reboot-completed identifies the completion notification",
			reason:       "reboot-completed",
			wantContains: []string{"reboot completed"},
		},
		{
			name:         "reason reboot produces subject containing REBOOTED",
			reason:       "reboot",
			wantContains: []string{"REBOOTED"},
		},
		{
			name:         "reason replace produces subject containing REPLACED",
			reason:       "replace",
			wantContains: []string{"REPLACED"},
		},
		{
			name:         "reason paging produces subject containing paging",
			reason:       "paging",
			wantContains: []string{"paging"},
		},
		{
			name:         "reason dry-run-reboot produces subject containing DRY-RUN and reboot",
			reason:       "dry-run-reboot",
			wantContains: []string{"DRY-RUN", "reboot"},
		},
		{
			name:         "unmatched policy produces notify-only subject",
			reason:       "no-matching-tolerance-config",
			wantContains: []string{"No matching ToleranceConfig", "notify only"},
		},
		{
			name:         "reason not-allowed produces subject containing auto-action disabled",
			reason:       "not-allowed",
			wantContains: []string{"auto-action disabled"},
		},
		{
			name:         "reason escalate-paging produces subject containing ESCALATION",
			reason:       "escalate-paging",
			wantContains: []string{"ESCALATION"},
		},
		{
			name:         "unknown reason produces subject containing the reason in parentheses",
			reason:       "replacement-timeout",
			wantContains: []string{"(replacement-timeout)"},
		},
		{
			name:         "dry-run-replace produces subject with DRY-RUN and replace",
			reason:       "dry-run-replace",
			wantContains: []string{"DRY-RUN", "replace"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subject := buildSNSSubject(tt.reason)
			for _, want := range tt.wantContains {
				if !strings.Contains(subject, want) {
					t.Errorf("buildSNSSubject(%q) = %q, want it to contain %q", tt.reason, subject, want)
				}
			}
		})
	}
}
