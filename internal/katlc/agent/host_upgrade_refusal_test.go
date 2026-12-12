package agent

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/katlc/agentapi"
)

// A request that does not set report_refusal, such as one from a released
// source, must keep seeing the refusal as an error.
func TestReportableRefusalRequiresTheRequest(t *testing.T) {
	refusal := &upgradeConfigRefusal{message: "refused"}
	wrapped := fmt.Errorf("prepare: %w", refusal)

	if got := reportableRefusal(true, wrapped); got != refusal {
		t.Fatalf("asked refusal = %v, want the refusal", got)
	}
	if got := reportableRefusal(false, wrapped); got != nil {
		t.Fatalf("unasked refusal = %v, want it to stay an error", got)
	}
	if got := reportableRefusal(true, errors.New("disk full")); got != nil {
		t.Fatalf("other error = %v, want it to stay an error", got)
	}
}

// Only a dry run can answer a refusal with a preview. Acceptance, which can
// stage the upgrade, must fail on a refusal even when the flag is set.
func TestWantsRefusalReportIsDryRunOnly(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dryRun, flag bool
		want         bool
	}{
		{"dry run asking", true, true, true},
		{"dry run not asking", true, false, false},
		{"mutation asking", false, true, false},
		{"mutation not asking", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &agentapi.SubmitOperationRequest{DryRun: tc.dryRun, HostUpgrade: &agentapi.HostUpgradeOperationRequest{ReportRefusal: tc.flag}}
			if got := wantsRefusalReport(req); got != tc.want {
				t.Fatalf("wantsRefusalReport = %v, want %v", got, tc.want)
			}
		})
	}
}

// The variable the source sets must be the one the target reads: a source that
// asks sets the target's request, and one that does not leaves it unset.
func TestReportRefusalReachesTarget(t *testing.T) {
	for _, asked := range []bool{true, false} {
		env := map[string]string{}
		for _, arg := range refusalSetenv(asked) {
			name, value, _ := strings.Cut(strings.TrimPrefix(arg, "--setenv="), "=")
			env[name] = value
		}

		if got := ReportRefusalRequested(func(name string) string { return env[name] }); got != asked {
			t.Fatalf("source asked = %v, target saw %v", asked, got)
		}
	}
}
