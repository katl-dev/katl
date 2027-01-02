package configapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/kubeletstartup"
)

func TestExecutorActivatesSelectedConfextAndRecordsSuccess(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainBootstrapNodeMetadata}})
	statusPath := executorStatusPath(t, plan)
	activator := &fakeActivator{}
	runner := &fakeCommandRunner{}

	status, _, err := Executor{
		Runner:     runner,
		Activator:  activator,
		StatusPath: statusPath,
		Now:        fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if status.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("phase = %q, want active", status.Phase)
	}
	if activator.activated != plan.GenerationRecord.GenerationID || activator.rollbackTarget != "" {
		t.Fatalf("activator = %#v", activator)
	}
	for _, action := range status.DomainActions {
		if action.Status != generation.ConfigApplyActionPassed {
			t.Fatalf("action = %#v, want passed", action)
		}
	}
	persisted, err := generation.ReadConfigApplyStatus(statusPath)
	if err != nil {
		t.Fatalf("ReadConfigApplyStatus() error = %v", err)
	}
	if persisted.Phase != generation.ConfigApplyPhaseActive || persisted.DomainActions[0].Status != generation.ConfigApplyActionPassed {
		t.Fatalf("persisted status = %#v", persisted)
	}
}

func TestExecutorRestartsKubeletOnlyForChangesItReads(t *testing.T) {
	for _, tt := range []struct {
		name    string
		domains []Change
		restart bool
	}{
		{name: "extensions", domains: []Change{{Domain: DomainSystemExtensions, LivePreflightOK: true}, {Domain: DomainSystemExtensionAdmission, LivePreflightOK: true}}},
		{name: "extensions and node metadata", domains: []Change{{Domain: DomainSystemExtensions, LivePreflightOK: true}, {Domain: DomainBootstrapNodeMetadata}}, restart: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			link := filepath.Join(root, "run/confexts", generation.GeneratedConfextName)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/generation/1", link); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(root, "run/katl/kubelet-startup.json")
			if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(record, []byte(`{"invocationID":"0123456789abcdef0123456789abcdef","bootID":"boot-1","confextTarget":"/generation/1","notBefore":"2026-01-01T00:00:01Z"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			activator := &relinkingActivator{link: link, target: "/generation/2"}

			_, _, err := Executor{
				Root: root, Runner: &fakeCommandRunner{}, Activator: activator, Now: fixedNow,
			}.ExecuteLive(context.Background(), liveExecutorPlan(t, tt.domains))
			if err != nil {
				t.Fatalf("ExecuteLive() error = %v", err)
			}

			startup, err := kubeletstartup.Read(root)
			if err != nil {
				t.Fatal(err)
			}
			if changed, err := startup.ConfextChanged(root); changed != tt.restart || err != nil {
				t.Fatalf("ConfextChanged() = %v, %v, want %v", changed, err, tt.restart)
			}
		})
	}
}

// relinkingActivator moves the active node configuration, as activation does.
type relinkingActivator struct {
	fakeActivator
	link, target string
}

func (a *relinkingActivator) Activate(context.Context, generation.Record) error {
	if err := os.Remove(a.link); err != nil {
		return err
	}
	return os.Symlink(a.target, a.link)
}

func TestExecutorStagesKubeadmInput(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{
		{Domain: DomainKubeadmConfig},
		{Domain: DomainSelectedKubeadmConfig},
	})
	runner := &fakeCommandRunner{}

	status, _, err := Executor{
		Runner:    runner,
		Activator: &fakeActivator{},
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
	for _, action := range status.DomainActions {
		if action.Status != generation.ConfigApplyActionSkipped || action.Action != "kubeadm-operation-required" {
			t.Fatalf("action = %#v, want component reconciliation deferred to kubeadm", action)
		}
	}
}

func TestExecutorActivatesPreparedVolumesBeforeReportingSuccess(t *testing.T) {
	root := t.TempDir()
	plan := liveExecutorPlan(t, []Change{{Domain: DomainVolumes}})
	current := baseManifest()
	desired := baseManifest()
	desired.Install.Volumes = []manifest.Volume{{
		Name: "local-hostpath", Selector: manifest.VolumeSelector{Partition: &manifest.PartitionSelector{}}, Filesystem: "xfs",
	}}
	if err := WriteGenerationManifest(root, plan.GenerationRecord.ConfigApply.PreviousGeneration, current); err != nil {
		t.Fatal(err)
	}
	if err := WriteGenerationManifest(root, plan.GenerationRecord.GenerationID, desired); err != nil {
		t.Fatal(err)
	}
	runner := &fakeCommandRunner{}
	status, _, err := Executor{
		Root: root, Runner: runner, Activator: &fakeActivator{}, Now: fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if status.Phase != generation.ConfigApplyPhaseActive {
		t.Fatalf("status=%#v", status)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh,systemd-daemon-reload,systemd-reset-failed-before-start,volume-mount-activate,systemd-units-settle,systemd-state-katl-volumes-activate.service"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestExecutorAllowsKubeadmInputBeforeKubeletUnitExists(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainKubeadmConfig}})
	runner := &fakeCommandRunner{}
	activator := &fakeActivator{}

	status, _, err := Executor{
		Runner:    runner,
		Activator: activator,
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if status.Phase != generation.ConfigApplyPhaseActive || status.DomainActions[0].Status != generation.ConfigApplyActionSkipped {
		t.Fatalf("status = %#v, want active kubeadm input", status)
	}
	if activator.rollbackTarget != "" {
		t.Fatalf("rollback target = %q, want no rollback", activator.rollbackTarget)
	}
}

func TestExecutorFailureRecordsRollbackAndRedactsStatus(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainAPIProxy}})
	statusPath := executorStatusPath(t, plan)
	activator := &fakeActivator{}
	secret := "abcdef.0123456789abcdef"
	runner := &fakeCommandRunner{
		results: map[string]CommandResult{
			"api-proxy-restart": {ExitStatus: 1, Stderr: "failed with token " + secret},
		},
	}

	status, _, err := Executor{
		Runner:     runner,
		Activator:  activator,
		StatusPath: statusPath,
		Now:        fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil {
		t.Fatalf("ExecuteLive() error = nil, status = %#v", status)
	}
	if status.Phase != generation.ConfigApplyPhaseRolledBack || status.Rollback == nil {
		t.Fatalf("status = %#v, want rolled-back with rollback record", status)
	}
	if activator.rollbackTarget != "2026.06.05-001" {
		t.Fatalf("rollback target = %q", activator.rollbackTarget)
	}
	if strings.Contains(status.FailureReason, secret) || strings.Contains(status.DomainActions[0].Diagnostic, secret) {
		t.Fatalf("status leaked secret: %#v", status)
	}
	if !strings.Contains(status.FailureReason, "[REDACTED BOOTSTRAP TOKEN]") {
		t.Fatalf("failure reason = %q, want redacted token marker", status.FailureReason)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh,systemd-daemon-reload,systemd-reset-failed-before-start,api-proxy-restart,systemd-state-katl-api-proxy.service,systemd-confext-refresh,systemd-daemon-reload,systemd-reset-failed-before-start,api-proxy-restart,systemd-units-settle,systemd-state-katl-api-proxy.service"; got != want {
		t.Fatalf("commands = %q, want failed apply followed by rollback replay %q", got, want)
	}
	data, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatalf("persisted status leaked secret:\n%s", data)
	}
}

func executorStatusPath(t *testing.T, plan Result) string {
	t.Helper()
	path, err := generation.ConfigApplyStatusPath(t.TempDir(), plan.GenerationRecord.GenerationID)
	if err != nil {
		t.Fatalf("ConfigApplyStatusPath() error = %v", err)
	}
	return path
}

func TestExecutorRecordsRollbackFailure(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainAPIProxy}})
	activator := &fakeActivator{rollbackErr: errors.New("rollback failed with Bearer secret-token")}
	runner := &fakeCommandRunner{
		results: map[string]CommandResult{
			"api-proxy-restart": {ExitStatus: 1, Stderr: "proxy restart failed"},
		},
	}

	status, _, err := Executor{
		Runner:    runner,
		Activator: activator,
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil {
		t.Fatalf("ExecuteLive() error = nil, status = %#v", status)
	}
	if status.Phase != generation.ConfigApplyPhaseFailed || status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionFailed {
		t.Fatalf("rollback failure status = %#v", status)
	}
	if strings.Contains(status.Rollback.Reason, "secret-token") || !strings.Contains(status.Rollback.Reason, "Bearer [REDACTED]") {
		t.Fatalf("rollback reason was not redacted: %q", status.Rollback.Reason)
	}
}

func TestExecutorRecordsRollbackReplayFailure(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainAPIProxy}})
	runner := &fakeCommandRunner{
		results: map[string]CommandResult{
			"api-proxy-restart": {ExitStatus: 1, Stderr: "proxy restart failed"},
		},
		errs: map[string]error{
			"systemd-daemon-reload": errors.New("daemon reload failed with Bearer secret-token"),
		},
	}

	status, _, err := Executor{
		Runner:    runner,
		Activator: &fakeActivator{},
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil {
		t.Fatalf("ExecuteLive() error = nil, status = %#v", status)
	}
	if status.Phase != generation.ConfigApplyPhaseFailed || status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionFailed {
		t.Fatalf("rollback replay failure status = %#v", status)
	}
	if strings.Contains(status.Rollback.Reason, "secret-token") || !strings.Contains(status.Rollback.Reason, "Bearer [REDACTED]") {
		t.Fatalf("rollback reason was not redacted: %q", status.Rollback.Reason)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh,systemd-daemon-reload,systemd-confext-refresh,systemd-daemon-reload"; got != want {
		t.Fatalf("commands = %q, want failed apply followed by rollback replay %q", got, want)
	}
}

func TestExecutorRefusesForbiddenLiveActionsBeforeActivation(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{name: "kubeadm", argv: []string{"kubeadm", "init"}, want: "kubeadm"},
		{name: "kubectl", argv: []string{"kubectl", "apply", "-f", "x.yaml"}, want: "kubectl"},
		{name: "package manager", argv: []string{"apt-get", "install", "curl"}, want: "apt-get"},
		{name: "cni installer", argv: []string{"cilium", "install"}, want: "cilium"},
		{name: "gitops controller", argv: []string{"flux", "reconcile", "source", "git", "cluster"}, want: "flux"},
		{name: "etc kubernetes", argv: []string{"systemctl", "cat", "/etc/kubernetes/admin.conf"}, want: "/etc/kubernetes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := liveExecutorPlan(t, []Change{{Domain: DomainBootstrapNodeMetadata}})
			activator := &fakeActivator{}
			runner := &fakeCommandRunner{}
			status, _, err := Executor{
				Runner:    runner,
				Activator: activator,
				ActionCommands: map[string][]Command{
					DomainBootstrapNodeMetadata: {{Name: tt.name, Argv: tt.argv}},
				},
				Now: fixedNow,
			}.ExecuteLive(context.Background(), plan)
			if err == nil {
				t.Fatalf("ExecuteLive() error = nil, status = %#v", status)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want %q", err, tt.want)
			}
			if status.Phase != generation.ConfigApplyPhaseFailed {
				t.Fatalf("status phase = %q, want failed", status.Phase)
			}
			if activator.activated != "" || len(runner.commands) != 0 {
				t.Fatalf("forbidden action reached activation or runner: activator=%#v commands=%#v", activator, runner.commands)
			}
		})
	}
}

func TestExecutorRejectsNonLivePlans(t *testing.T) {
	plan, err := PlanChange(currentRecord(), NodeConfigurationChange{
		Sysexts:          currentRecord().Sysexts,
		APIVersion:       generation.APIVersion,
		Kind:             NodeConfigurationChangeKind,
		GenerationID:     "2026.06.05-002",
		SourceDigest:     strings.Repeat("d", 64),
		Apply:            Apply{Mode: generation.ApplyModeNextBoot},
		Changes:          []Change{{Domain: DomainNodeIdentity}},
		GeneratedConfext: candidateConfext("2026.06.05-002"),
	})
	if err != nil {
		t.Fatalf("PlanChange() error = %v", err)
	}
	status, _, err := Executor{
		Runner:    &fakeCommandRunner{},
		Activator: &fakeActivator{},
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil {
		t.Fatalf("ExecuteLive() error = nil, status = %#v", status)
	}
	if !strings.Contains(err.Error(), "accepted live plan") {
		t.Fatalf("error = %q", err)
	}
}

func TestExecutorDoesNotActivateVIPWithoutOwnership(t *testing.T) {
	root := t.TempDir()
	plan := liveExecutorPlan(t, []Change{{Domain: DomainControlPlaneEndpointVIP}})
	activator := &fakeActivator{}
	runner := &fakeCommandRunner{}

	status, _, err := Executor{
		Root:      root,
		Runner:    runner,
		Activator: activator,
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil || !strings.Contains(err.Error(), "VIP ownership is not enabled") {
		t.Fatalf("ExecuteLive() error = %v, want disabled ownership diagnostic", err)
	}
	if status.Phase != generation.ConfigApplyPhaseFailed {
		t.Fatalf("status phase = %q, want failed", status.Phase)
	}
	if activator.activated != "" || len(runner.commands) != 0 {
		t.Fatalf("disabled ownership reached activation: activator=%#v commands=%#v", activator, runner.commands)
	}
}

func TestExecutorReloadsEnabledVIP(t *testing.T) {
	root := t.TempDir()
	plan := liveExecutorPlan(t, []Change{{Domain: DomainControlPlaneEndpointVIP}})
	marker := filepath.Join(root, strings.TrimPrefix(plan.GenerationRecord.Confexts[0].Path, "/"), "etc/katl/apps/api-vip/ownership-enabled")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("enabled\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := &fakeCommandRunner{}

	_, _, err := Executor{
		Root:      root,
		Runner:    runner,
		Activator: &fakeActivator{},
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh,systemd-daemon-reload,endpoint-release,endpoint-link-reload,systemd-reset-failed-before-start,endpoint-resume,systemd-units-settle,systemd-state-katl-app-api-vip.service"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestExecutorRestartsAPIProxyAfterConfextActivation(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainAPIProxy}})
	runner := &fakeCommandRunner{}
	executor := Executor{Runner: runner, Activator: &fakeActivator{}, Now: fixedNow}
	if _, _, err := executor.ExecuteLive(context.Background(), plan); err != nil {
		t.Fatalf("ExecuteLive() error = %v", err)
	}
	if got, want := strings.Join(runner.commandNames(), ","), "systemd-confext-refresh,systemd-daemon-reload,systemd-reset-failed-before-start,api-proxy-restart,systemd-units-settle,systemd-state-katl-api-proxy.service"; got != want {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func liveExecutorPlan(t *testing.T, changes []Change) Result {
	t.Helper()
	plan, err := PlanChange(currentRecord(), NodeConfigurationChange{
		Sysexts:          currentRecord().Sysexts,
		APIVersion:       generation.APIVersion,
		Kind:             NodeConfigurationChangeKind,
		GenerationID:     "2026.06.05-002",
		SourceDigest:     strings.Repeat("d", 64),
		Apply:            Apply{Mode: generation.ApplyModeLive},
		Changes:          changes,
		GeneratedConfext: candidateConfext("2026.06.05-002"),
		RequestedAt:      fixedNow(),
	})
	if err != nil {
		t.Fatalf("PlanChange() error = %v, diagnostics = %#v", err, plan.Decision.Diagnostics)
	}
	return plan
}

type fakeActivator struct {
	activated      string
	rollbackTarget string
	activateErr    error
	rollbackErr    error
	// mergeErrs holds the result of the merge check of each generation.
	mergeErrs map[string]error
}

func (a *fakeActivator) CheckConfextMerge(_ context.Context, generationID string) error {
	return a.mergeErrs[generationID]
}

func (a *fakeActivator) Activate(_ context.Context, record generation.Record) error {
	a.activated = record.GenerationID
	return a.activateErr
}

func (a *fakeActivator) Rollback(_ context.Context, targetGenerationID string) error {
	a.rollbackTarget = targetGenerationID
	return a.rollbackErr
}

type fakeCommandRunner struct {
	commands []Command
	results  map[string]CommandResult
	errs     map[string]error
	sysctls  map[string]string
}

func (r *fakeCommandRunner) Run(_ context.Context, command Command) (CommandResult, error) {
	r.commands = append(r.commands, command)
	if err := r.errs[command.Name]; err != nil {
		return CommandResult{}, err
	}
	if result, ok := r.results[command.Name]; ok {
		delete(r.results, command.Name)
		return result, nil
	}
	if len(command.Argv) >= 3 && command.Argv[0] == "/usr/sbin/sysctl" {
		if r.sysctls == nil {
			r.sysctls = map[string]string{}
		}
		switch command.Argv[1] {
		case "-n":
			value := r.sysctls[command.Argv[2]]
			if value == "" {
				value = "0"
			}
			return CommandResult{ExitStatus: 0, Stdout: value + "\n"}, nil
		case "-w":
			key, value, ok := strings.Cut(command.Argv[2], "=")
			if ok {
				r.sysctls[key] = value
			}
			return CommandResult{ExitStatus: 0, Stdout: command.Argv[2] + "\n"}, nil
		}
	}
	return CommandResult{ExitStatus: 0}, nil
}

func (r *fakeCommandRunner) commandNames() []string {
	names := make([]string, 0, len(r.commands))
	for _, command := range r.commands {
		names = append(names, command.Name)
	}
	return names
}

func fixedNow() time.Time {
	return time.Date(2026, 6, 5, 17, 0, 0, 0, time.UTC)
}

func TestMaskRollbackRestoresRunningState(t *testing.T) {
	for _, initial := range []string{"active", "inactive"} {
		t.Run(initial, func(t *testing.T) {
			plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
			host := planHostConfigurationChange(manifest.HostConfiguration{}, manifest.HostConfiguration{MaskedUnits: []string{"bluetooth.service"}}, t.TempDir())
			activator := &fakeActivator{}
			runner := &fakeCommandRunner{results: map[string]CommandResult{
				"systemd-state-bluetooth.service":       {Stdout: initial},
				"systemd-mask-verify-bluetooth.service": {Stdout: "loaded"},
			}}

			status, _, err := (Executor{Runner: runner, Activator: activator, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)
			if err == nil || !strings.Contains(err.Error(), "want \"masked\"") {
				t.Fatalf("error = %v", err)
			}
			if status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionPassed {
				t.Fatalf("rollback = %#v", status.Rollback)
			}
			if activator.rollbackTarget != plan.GenerationRecord.ConfigApply.PreviousGeneration {
				t.Fatalf("rollback target = %q", activator.rollbackTarget)
			}
			restarted := false
			for _, command := range runner.commands {
				if strings.Join(command.Argv, " ") == "systemctl restart bluetooth.service" || strings.Join(command.Argv, " ") == "systemctl start bluetooth.service" {
					restarted = true
				}
			}
			if restarted != (initial == "active") {
				t.Fatalf("restarted = %t for previously %s unit", restarted, initial)
			}
		})
	}
}

func TestMasksRequireInactiveState(t *testing.T) {
	for _, observed := range []string{"inactive", "active"} {
		t.Run(observed, func(t *testing.T) {
			plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
			host := planHostConfigurationChange(manifest.HostConfiguration{}, manifest.HostConfiguration{MaskedUnits: []string{"bluetooth.service"}}, t.TempDir())
			runner := &fakeCommandRunner{results: map[string]CommandResult{
				"systemd-state-bluetooth.service":       {Stdout: "inactive"},
				"systemd-mask-verify-bluetooth.service": {Stdout: "masked"},
				"systemd-stop-verify-bluetooth.service": {Stdout: observed},
			}}

			_, _, err := (Executor{Runner: runner, Activator: &fakeActivator{}, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)
			if (err == nil) != (observed == "inactive") {
				t.Fatalf("observed %s: %v", observed, err)
			}
		})
	}
}

// Nothing consumes a confext merge that differs from the candidate's selection:
// the apply rolls back before running an action for the candidate.
func TestExecutorRollsBackWhenRemergeDiffers(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainBootstrapNodeMetadata}})
	activator := &fakeActivator{mergeErrs: map[string]error{
		plan.GenerationRecord.GenerationID: errors.New("confext image stray: merged but not selected"),
	}}
	runner := &fakeCommandRunner{}

	status, outcome, err := Executor{
		Runner:    runner,
		Activator: activator,
		Now:       fixedNow,
	}.ExecuteLive(context.Background(), plan)
	if err == nil || !strings.Contains(err.Error(), "confext image stray") {
		t.Fatalf("ExecuteLive() error = %v, want the image named", err)
	}
	if outcome == OutcomeApplied || activator.rollbackTarget == "" || status.Phase == generation.ConfigApplyPhaseActive {
		t.Fatalf("outcome = %v, phase = %q, rollback to %q", outcome, status.Phase, activator.rollbackTarget)
	}
	// Only the two refreshes ran before the rollback's own replay.
	names := runner.commandNames()
	if len(names) < 2 || names[0] != "systemd-confext-refresh" || names[1] != "systemd-confext-refresh" {
		t.Fatalf("commands = %v, want no action between the merge and the rollback", names)
	}
}
