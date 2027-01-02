package configapply

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/apivip"
	"github.com/katl-dev/katl/internal/kubeletstartup"
)

type Command struct {
	Name                string
	EffectAction        string
	EffectTarget        string
	Argv                []string
	ExpectedStdout      string
	Timeout             time.Duration
	SuccessExitStatuses []int
	// Units are the units the command starts, restarts or reloads. The apply
	// is not complete while one of them is failed.
	Units     []string
	sysfsGlob string
}

type CommandResult struct {
	ExitStatus int
	Stdout     string
	Stderr     string
}

type CommandRunner interface {
	Run(ctx context.Context, command Command) (CommandResult, error)
}

type ConfextActivator interface {
	Activate(ctx context.Context, record generation.Record) error
	Rollback(ctx context.Context, targetGenerationID string) error
	// CheckConfextMerge fails when the merged confexts differ from what the
	// generation selects, naming each image. It runs after every live re-merge
	// and before anything consumes it.
	CheckConfextMerge(ctx context.Context, generationID string) error
}

type Executor struct {
	Root           string
	Runner         CommandRunner
	Activator      ConfextActivator
	StatusPath     string
	ActionCommands map[string][]Command
	// Extensions is the change of mounted extensions that a live apply makes.
	Extensions *ExtensionSwitch
	// switched is set once the change of extensions has reached the node.
	switched          bool
	HostConfiguration *HostConfigurationChangePlan
	// ManagementAddress is the local address of the management session that
	// requested the apply; netdev changes must not remove it.
	ManagementAddress   netip.Addr
	NetdevSettleTimeout time.Duration
	// ResolveHost resolves control-plane endpoint names; nil uses the system resolver.
	ResolveHost func(ctx context.Context, host string) ([]netip.Addr, error)
	Timeout     time.Duration
	Now         func() time.Time
	// statusWriter replaces the durable status write in tests.
	statusWriter func(string, generation.ConfigApplyStatus) error
}

// Outcome is what a live apply did to the running system. It is decided by
// what ran, so it holds even when the status could not be recorded.
type Outcome int

const (
	// OutcomeRollbackNotAttempted claims nothing about the running system: no
	// rollback ran, and changes may be live. It is the zero value so that an
	// error without a decided outcome is never read as harmless.
	OutcomeRollbackNotAttempted Outcome = iota
	OutcomeApplied
	OutcomeRefusedBeforeActivation
	OutcomeRolledBack
	OutcomeRollbackFailed
)

func (e Executor) ExecuteLive(ctx context.Context, plan Result) (generation.ConfigApplyStatus, Outcome, error) {
	refuse := func(err error) (generation.ConfigApplyStatus, Outcome, error) {
		return plan.Status, OutcomeRefusedBeforeActivation, err
	}
	if plan.Decision.AcceptedMode != generation.ApplyModeLive {
		return refuse(fmt.Errorf("config apply executor requires accepted live plan, got %q", plan.Decision.AcceptedMode))
	}
	if plan.GenerationRecord.ConfigApply == nil {
		return refuse(errors.New("config apply executor requires runtime config generation metadata"))
	}
	if e.Runner == nil {
		return refuse(errors.New("config apply executor requires command runner"))
	}
	if e.Activator == nil {
		return refuse(errors.New("config apply executor requires confext activator"))
	}
	status := plan.Status
	if len(status.DomainActions) == 0 {
		status.DomainActions = domainActions(generation.ApplyModeLive, plan.Decision.ChangedDomains)
	}
	if err := e.preflight(status.DomainActions); err != nil {
		return e.failBeforeActivation(status, err)
	}
	sysctlSnapshot, err := e.snapshotHostSysctls(ctx, status.DomainActions)
	if err != nil {
		return e.failBeforeActivation(status, err)
	}
	if e.HostConfiguration != nil {
		host := *e.HostConfiguration
		host.rollbackCommands = append([]Command(nil), host.rollbackCommands...)
		e.HostConfiguration = &host
		if err := e.prepareHostSystemd(ctx); err != nil {
			return e.failBeforeActivation(status, err)
		}
		if err := e.prepareNetdevs(ctx); err != nil {
			return e.failBeforeActivation(status, err)
		}
	}
	if containsDomainAction(status.DomainActions, DomainControlPlaneEndpointVIP) {
		enabled, err := e.endpointOwnershipEnabled(plan.GenerationRecord)
		if err != nil {
			return e.failBeforeActivation(status, err)
		}
		if !enabled {
			return e.failBeforeActivation(status, errors.New("control-plane endpoint VIP cannot be applied because VIP ownership is not enabled"))
		}
	}
	status, err = generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseActivating, e.now())
	if err != nil {
		return e.failBeforeActivation(status, err)
	}
	if err := e.writeStatus(status); err != nil {
		return e.failBeforeActivation(status, err)
	}

	beforeActions := e.HostConfiguration != nil && len(e.HostConfiguration.beforeCommands) > 0
	if beforeActions {
		for _, command := range e.HostConfiguration.beforeCommands {
			result, err := e.Runner.Run(ctx, command)
			if err == nil && !commandSucceeded(command, result) {
				err = commandFailure(command, result)
			}
			if err != nil {
				return e.failAndRollback(ctx, status, plan, err, true, sysctlSnapshot)
			}
		}
	}
	// A node whose inputs cannot be read keeps its record, which at worst
	// restarts kubelet.
	kubeletInputs, kubeletInputsErr := kubeletstartup.ReadInputs(e.Root)
	if err := e.Activator.Activate(ctx, plan.GenerationRecord); err != nil {
		return e.failAndRollback(ctx, status, plan, fmt.Errorf("activate selected confext: %w", err), beforeActions, sysctlSnapshot)
	}
	if err := e.refreshConfext(ctx); err != nil {
		return e.failAndRollback(ctx, status, plan, err, beforeActions, sysctlSnapshot)
	}
	if err := e.Activator.CheckConfextMerge(ctx, plan.GenerationRecord.GenerationID); err != nil {
		return e.failAndRollback(ctx, status, plan, err, beforeActions, sysctlSnapshot)
	}
	if e.Extensions != nil {
		var err error
		if e.switched, err = e.switchExtensions(ctx, *e.Extensions); err != nil {
			return e.failAndRollback(ctx, status, plan, err, true, sysctlSnapshot)
		}
	}

	if err := e.runActions(ctx, &status); err != nil {
		return e.failAndRollback(ctx, status, plan, err, true, sysctlSnapshot)
	}

	status, err = generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseActive, e.now())
	if err != nil {
		return e.failAndRollback(ctx, status, plan, err, true, sysctlSnapshot)
	}
	// An apply that cannot be recorded is not kept, like a failed action.
	if err := e.writeStatus(status); err != nil {
		return e.failAndRollback(ctx, status, plan, err, true, sysctlSnapshot)
	}
	if kubeletInputsErr == nil && onlyExtensionDomains(status.DomainActions) {
		// The apply has succeeded; failing to retain costs a kubelet restart.
		_ = kubeletstartup.Retain(e.Root, kubeletInputs)
	}
	return status, OutcomeApplied, nil
}

// onlyExtensionDomains reports whether an apply changes nothing but system
// extensions, none of which kubelet reads beyond its startup inputs.
func onlyExtensionDomains(actions []generation.ConfigApplyDomainAction) bool {
	return !slices.ContainsFunc(actions, func(action generation.ConfigApplyDomainAction) bool {
		return action.Domain != DomainSystemExtensions && action.Domain != DomainSystemExtensionAdmission
	})
}

func (e Executor) failBeforeActivation(status generation.ConfigApplyStatus, cause error) (generation.ConfigApplyStatus, Outcome, error) {
	status, markErr := generation.MarkConfigApplyFailed(status, cause, e.now())
	return status, OutcomeRefusedBeforeActivation, withStatusError(cause, errors.Join(markErr, e.writeStatus(status)))
}

// withStatusError keeps cause first when the status could not be recorded too.
func withStatusError(cause, statusErr error) error {
	if statusErr == nil {
		return cause
	}
	return fmt.Errorf("%w; record config apply status: %w", cause, statusErr)
}

func containsDomainAction(actions []generation.ConfigApplyDomainAction, domain string) bool {
	for _, action := range actions {
		if action.Domain == domain {
			return true
		}
	}
	return false
}

func (e Executor) endpointOwnershipEnabled(record generation.Record) (bool, error) {
	for _, candidate := range record.Confexts {
		if !generation.IsGeneratedConfextName(candidate.Name) {
			continue
		}
		root := filepath.Clean(e.Root)
		if strings.TrimSpace(e.Root) == "" {
			root = string(filepath.Separator)
		}
		path := filepath.Join(root, strings.TrimPrefix(candidate.Path, "/"), strings.TrimPrefix(apivip.OwnershipEnabledPath, "/"))
		info, err := os.Stat(path)
		switch {
		case err == nil:
			return info.Mode().IsRegular(), nil
		case errors.Is(err, os.ErrNotExist):
			return false, nil
		default:
			return false, fmt.Errorf("inspect API VIP ownership configuration: %w", err)
		}
	}
	return false, nil
}

func (e Executor) runActions(ctx context.Context, status *generation.ConfigApplyStatus) error {
	if e.HostConfiguration != nil {
		defer func() { e.HostConfiguration.netdevs.onDelete = nil }()
	}
	for i := range status.DomainActions {
		action := &status.DomainActions[i]
		if action.Status == generation.ConfigApplyActionSkipped {
			continue
		}
		if action.Domain == DomainHostConfiguration && e.HostConfiguration != nil {
			e.HostConfiguration.netdevs.onDelete = func(name string) {
				markNetdevDeleting(action, name)
				_ = e.writeStatus(*status)
			}
		}
		if action.Domain == DomainHostConfiguration {
			if err := e.applyHostSysctls(ctx, action, status); err != nil {
				action.Status = generation.ConfigApplyActionFailed
				action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
				_ = e.writeStatus(*status)
				return err
			}
		}
		commands, err := e.commandsForDomain(action.Domain)
		if err != nil {
			action.Status = generation.ConfigApplyActionFailed
			action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
			_ = e.writeStatus(*status)
			return err
		}
		for _, command := range commands {
			if e.HostConfiguration != nil && command.Name == "systemd-units-enable" {
				e.HostConfiguration.enablementStarted = true
			}
			result, err := e.runUnitCommand(ctx, command)
			if err != nil {
				markHostEffect(action, command, generation.ConfigApplyActionFailed, err)
				action.Status = generation.ConfigApplyActionFailed
				action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
				_ = e.writeStatus(*status)
				return fmt.Errorf("%s: %w", command.Name, err)
			}
			if !commandSucceeded(command, result) {
				err := e.withUnitJournals(ctx, commandFailure(command, result), command.Units)
				markHostEffect(action, command, generation.ConfigApplyActionFailed, err)
				action.Status = generation.ConfigApplyActionFailed
				action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
				_ = e.writeStatus(*status)
				return err
			}
			markHostEffect(action, command, generation.ConfigApplyActionPassed, nil)
			if action.Domain == DomainHostConfiguration {
				if err := e.writeStatus(*status); err != nil {
					return err
				}
			}
		}
		if action.Domain == DomainHostConfiguration && e.HostConfiguration != nil {
			err := e.reconcileNetdevs(ctx)
			markNetdevEffects(action, e.HostConfiguration.netdevs, err)
			if err != nil {
				action.Status = generation.ConfigApplyActionFailed
				action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
				_ = e.writeStatus(*status)
				return err
			}
		}
		if err := e.verifyUnits(ctx, commandUnits(commands)); err != nil {
			action.Status = generation.ConfigApplyActionFailed
			action.Diagnostic = generation.RedactConfigApplyMessage(err.Error())
			_ = e.writeStatus(*status)
			return err
		}
		action.Status = generation.ConfigApplyActionPassed
		if action.Domain == DomainHostConfiguration && e.HostConfiguration != nil {
			for i := range action.Effects {
				effect := &action.Effects[i]
				if effect.Status != generation.ConfigApplyActionPlanned {
					continue
				}
				unit := strings.TrimPrefix(effect.Target, "systemd unit ")
				if unit != effect.Target {
					effect.Status = generation.ConfigApplyActionPassed
					if slices.Contains(e.HostConfiguration.inactiveNotifications, unit) {
						effect.Status = generation.ConfigApplyActionSkipped
						effect.Diagnostic = "unit was inactive; left stopped"
					}
				}
			}
		}
		if action.Domain != DomainHostConfiguration {
			action.Diagnostic = ""
		}
		if err := e.writeStatus(*status); err != nil {
			return err
		}
	}
	return nil
}

// runUnitCommand runs command, first clearing the failure and start limit of
// the units it starts. Earlier failed starts, such as those of the
// configuration being rolled back, must not refuse this one.
func (e Executor) runUnitCommand(ctx context.Context, command Command) (CommandResult, error) {
	if len(command.Units) > 0 {
		// Exit status 1 means a unit is not loaded, so has nothing to clear.
		reset := Command{
			Name:                "systemd-reset-failed-before-start",
			Argv:                append([]string{"systemctl", "reset-failed"}, command.Units...),
			Timeout:             e.timeout(),
			SuccessExitStatuses: []int{1},
		}
		result, err := e.Runner.Run(ctx, reset)
		if err == nil && !commandSucceeded(reset, result) {
			err = commandFailure(reset, result)
		}
		if err != nil {
			return CommandResult{}, err
		}
	}
	return e.Runner.Run(ctx, command)
}

func commandUnits(commands []Command) []string {
	var units []string
	for _, command := range commands {
		units = append(units, command.Units...)
	}
	slices.Sort(units)
	return slices.Compact(units)
}

func (e Executor) preflight(actions []generation.ConfigApplyDomainAction) error {
	if err := validateBoundedCommand(e.confextRefreshCommand()); err != nil {
		return err
	}
	for _, action := range actions {
		if action.Status == generation.ConfigApplyActionSkipped {
			continue
		}
		commands, err := e.commandsForDomain(action.Domain)
		if err != nil {
			return err
		}
		for _, command := range commands {
			if err := validateBoundedCommand(command); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e Executor) confextRefreshCommand() Command {
	return Command{
		Name:    "systemd-confext-refresh",
		Argv:    []string{"systemd-confext", "refresh"},
		Timeout: e.timeout(),
	}
}

func (e Executor) refreshConfext(ctx context.Context) error {
	command := e.confextRefreshCommand()
	result, err := e.Runner.Run(ctx, command)
	if err != nil {
		return fmt.Errorf("%s: %w", command.Name, err)
	}
	if result.ExitStatus != 0 {
		return commandFailure(command, result)
	}
	return nil
}

func (e Executor) commandsForDomain(domain string) ([]Command, error) {
	if commands, ok := e.ActionCommands[domain]; ok {
		return withDefaults(commands, e.timeout()), nil
	}
	if domain == DomainHostConfiguration && e.HostConfiguration != nil {
		return withDefaults(e.HostConfiguration.Commands, e.timeout()), nil
	}
	commands := []Command{{
		Name: "systemd-daemon-reload",
		Argv: []string{"systemctl", "daemon-reload"},
	}}
	switch domain {
	case DomainGenerationRetention, DomainBootstrapNodeMetadata, DomainKubernetesNodeMetadata, DomainSystemExtensionAdmission, DomainSystemExtensions:
		// Consumers read these files directly after confext activation.
		return nil, nil
	case DomainKubeadmConfig, DomainSelectedKubeadmConfig:
		// Effective Kubernetes configuration must be repaired before restarting
		// its consumer. The component operation owns that transition.
		return nil, nil
	case DomainResolved:
		commands = append(commands, Command{Name: "systemd-resolved-reload", Argv: []string{"systemctl", "reload-or-restart", "systemd-resolved.service"}, Units: []string{"systemd-resolved.service"}})
	case DomainTmpfiles:
		commands = append(commands, Command{Name: "systemd-tmpfiles", Argv: []string{"systemd-tmpfiles", "--create", "--remove"}})
	case DomainVolumes:
		// The activation unit checks every binding by the binding rule before it
		// starts the mounts, as it does at boot.
		commands = append(commands, Command{Name: "volume-mount-activate", Argv: []string{"systemctl", "restart", "katl-volumes-activate.service"}, Units: []string{"katl-volumes-activate.service"}})
	case DomainAPIProxy:
		commands = append(commands, Command{Name: "api-proxy-restart", Argv: []string{"systemctl", "restart", "katl-api-proxy.service"}, Units: []string{"katl-api-proxy.service"}})
	case DomainControlPlaneEndpointVIP:
		commands = append(
			commands,
			Command{Name: "endpoint-release", Argv: []string{"systemctl", "stop", "katl-app-api-vip.service"}},
			Command{Name: "endpoint-link-reload", Argv: []string{"networkctl", "reload"}},
			Command{Name: "endpoint-resume", Argv: []string{"systemctl", "start", "katl-app-api-vip.service"}, Units: []string{"katl-app-api-vip.service"}},
		)
	default:
		return nil, fmt.Errorf("domain %q has no bounded live executor action", domain)
	}
	return withDefaults(commands, e.timeout()), nil
}

func (e Executor) snapshotHostSysctls(ctx context.Context, actions []generation.ConfigApplyDomainAction) (map[string]string, error) {
	if !containsDomainAction(actions, DomainHostConfiguration) || e.HostConfiguration == nil || len(e.HostConfiguration.SysctlAssignments) == 0 {
		return nil, nil
	}
	snapshot := make(map[string]string, len(e.HostConfiguration.SysctlAssignments))
	for _, assignment := range e.HostConfiguration.SysctlAssignments {
		command := Command{
			Name:    "sysctl-snapshot-" + assignment.Key,
			Argv:    []string{"/usr/sbin/sysctl", "-n", assignment.Key},
			Timeout: e.timeout(),
		}
		if err := validateBoundedCommand(command); err != nil {
			return nil, err
		}
		result, err := e.Runner.Run(ctx, command)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", command.Name, err)
		}
		if !commandSucceeded(command, result) {
			return nil, commandFailure(command, result)
		}
		value := strings.TrimSpace(result.Stdout)
		if value == "" || strings.ContainsAny(value, "\x00\r\n") {
			return nil, fmt.Errorf("sysctl %q returned an unsafe runtime value", assignment.Key)
		}
		snapshot[assignment.Key] = value
	}
	return snapshot, nil
}

func (e Executor) applyHostSysctls(ctx context.Context, action *generation.ConfigApplyDomainAction, status *generation.ConfigApplyStatus) error {
	if e.HostConfiguration == nil {
		return nil
	}
	for _, assignment := range e.HostConfiguration.SysctlAssignments {
		apply := Command{
			Name:    "sysctl-apply-" + assignment.Key,
			Argv:    []string{"/usr/sbin/sysctl", "-w", assignment.Key + "=" + assignment.Value},
			Timeout: e.timeout(),
		}
		result, err := e.Runner.Run(ctx, apply)
		if err != nil {
			markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionFailed, err)
			return fmt.Errorf("%s: %w", apply.Name, err)
		}
		if !commandSucceeded(apply, result) {
			err := commandFailure(apply, result)
			markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionFailed, err)
			return err
		}
		verify := Command{
			Name:    "sysctl-verify-" + assignment.Key,
			Argv:    []string{"/usr/sbin/sysctl", "-n", assignment.Key},
			Timeout: e.timeout(),
		}
		result, err = e.Runner.Run(ctx, verify)
		if err != nil {
			markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionFailed, err)
			return fmt.Errorf("%s: %w", verify.Name, err)
		}
		if !commandSucceeded(verify, result) {
			err := commandFailure(verify, result)
			markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionFailed, err)
			return err
		}
		if strings.TrimSpace(result.Stdout) != assignment.Value {
			err := fmt.Errorf("sysctl %q verification returned %q, want %q", assignment.Key, strings.TrimSpace(result.Stdout), assignment.Value)
			markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionFailed, err)
			return err
		}
		markEffect(action, "apply-and-verify", "sysctl "+assignment.Key, generation.ConfigApplyActionPassed, nil)
		if err := e.writeStatus(*status); err != nil {
			return err
		}
	}
	return nil
}

func markHostEffect(action *generation.ConfigApplyDomainAction, command Command, result string, cause error) {
	if action == nil || strings.TrimSpace(command.EffectAction) == "" || strings.TrimSpace(command.EffectTarget) == "" {
		return
	}
	markEffect(action, command.EffectAction, command.EffectTarget, result, cause)
}

func markEffect(action *generation.ConfigApplyDomainAction, effectAction, target, result string, cause error) {
	if action == nil {
		return
	}
	for i := range action.Effects {
		effect := &action.Effects[i]
		if effect.Action != effectAction || effect.Target != target {
			continue
		}
		effect.Status = result
		effect.Diagnostic = ""
		if cause != nil {
			effect.Diagnostic = generation.RedactConfigApplyMessage(cause.Error())
		}
		return
	}
}

func (e Executor) restoreHostSysctls(ctx context.Context, snapshot map[string]string) error {
	if len(snapshot) == 0 {
		return nil
	}
	keys := make([]string, 0, len(snapshot))
	for key := range snapshot {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		command := Command{
			Name:    "sysctl-restore-" + key,
			Argv:    []string{"/usr/sbin/sysctl", "-w", key + "=" + snapshot[key]},
			Timeout: e.timeout(),
		}
		result, err := e.Runner.Run(ctx, command)
		if err != nil {
			return fmt.Errorf("%s: %w", command.Name, err)
		}
		if !commandSucceeded(command, result) {
			return commandFailure(command, result)
		}
	}
	return nil
}

func (e Executor) failAndRollback(ctx context.Context, status generation.ConfigApplyStatus, plan Result, cause error, replayActions bool, sysctlSnapshot map[string]string) (generation.ConfigApplyStatus, Outcome, error) {
	// A cancelled apply still needs a bounded opportunity to restore the last
	// generation and its observed service state.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), max(e.timeout(), 2*time.Minute))
	defer cancel()
	// Recording the status never gates the rollback: the disk that refuses the
	// write is often why the rollback is needed.
	var statusErr error
	record := func(markErr error) {
		if err := errors.Join(markErr, e.writeStatus(status)); err != nil {
			statusErr = err
		}
	}
	status, markErr := generation.MarkConfigApplyFailed(status, cause, e.now())
	record(markErr)
	target := plan.GenerationRecord.ConfigApply.PreviousGeneration
	status, markErr = generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseRollingBack, e.now())
	record(markErr)
	if replayActions {
		if err := e.rollbackNetdevs(ctx); err != nil {
			return e.markRollbackFailed(status, target, cause, err, statusErr)
		}
	}
	if replayActions && e.HostConfiguration != nil {
		commands := slices.Clone(e.HostConfiguration.beforeRollbackCommands)
		if e.HostConfiguration.enablementStarted {
			commands = append(commands, withDefaults(runtimeDisableCommands(e.HostConfiguration.unitsToEnable), e.timeout())...)
		}
		for _, command := range commands {
			result, err := e.Runner.Run(ctx, command)
			if err == nil && !commandSucceeded(command, result) {
				err = commandFailure(command, result)
			}
			if err != nil {
				return e.markRollbackFailed(status, target, cause, err, statusErr)
			}
		}
		for _, unit := range e.HostConfiguration.resetFailures {
			state, err := e.systemdProperty(ctx, unit, "ActiveState")
			if err != nil {
				return e.markRollbackFailed(status, target, cause, err, statusErr)
			}
			if state != "failed" {
				continue
			}
			command := Command{Name: "systemd-reset-failed-" + unit, Argv: []string{"systemctl", "reset-failed", unit}, Timeout: e.timeout()}
			result, err := e.Runner.Run(ctx, command)
			if err == nil && !commandSucceeded(command, result) {
				err = commandFailure(command, result)
			}
			if err != nil {
				return e.markRollbackFailed(status, target, cause, err, statusErr)
			}
		}
	}
	if err := e.relink(ctx, target); err != nil {
		return e.markRollbackFailed(status, target, cause, err, statusErr)
	}
	// A differing merge does not stop a running rollback. Stopping here would
	// leave the node between the two generations, so restore the rest and then
	// report the difference.
	mergeErr := e.Activator.CheckConfextMerge(ctx, target)
	failed := func(err error) (generation.ConfigApplyStatus, Outcome, error) {
		return e.markRollbackFailed(status, target, cause, errors.Join(mergeErr, err), statusErr)
	}
	if e.switched {
		reverse := ExtensionSwitch{From: e.Extensions.To, To: e.Extensions.From}
		if _, err := e.switchExtensions(ctx, reverse); err != nil {
			return failed(err)
		}
	}
	if replayActions {
		if replayErr := e.replayRollbackActions(ctx, status.DomainActions, sysctlSnapshot); replayErr != nil {
			return failed(replayErr)
		}
		if restoreErr := e.restoreNetdevs(ctx); restoreErr != nil {
			return failed(restoreErr)
		}
	}
	if mergeErr != nil {
		return failed(nil)
	}
	status, markErr = generation.MarkConfigApplyRollback(status, target, generation.ConfigApplyActionPassed, cause.Error(), e.now())
	record(markErr)
	return status, OutcomeRolledBack, withStatusError(cause, statusErr)
}

// relink links the generation id and merges its confexts again.
func (e Executor) relink(ctx context.Context, id string) error {
	if err := e.Activator.Rollback(ctx, id); err != nil {
		return err
	}
	return e.refreshConfext(ctx)
}

// relinkConfexts is relink that also fails when the merge differs from the
// selection, for a caller that must not start or reload anything that reads a
// differing merge.
func (e Executor) relinkConfexts(ctx context.Context, id string) error {
	if err := e.relink(ctx, id); err != nil {
		return err
	}
	return e.Activator.CheckConfextMerge(ctx, id)
}

func (e Executor) replayRollbackActions(ctx context.Context, actions []generation.ConfigApplyDomainAction, sysctlSnapshot map[string]string) error {
	for _, action := range actions {
		if action.Status == generation.ConfigApplyActionSkipped {
			continue
		}
		if action.Domain == DomainHostConfiguration {
			if err := e.restoreHostSysctls(ctx, sysctlSnapshot); err != nil {
				return err
			}
		}
		commands, err := e.commandsForDomain(action.Domain)
		if err != nil {
			return err
		}
		if action.Domain == DomainHostConfiguration && e.HostConfiguration != nil && e.HostConfiguration.rollbackCommands != nil {
			commands = withDefaults(e.HostConfiguration.rollbackCommands, e.timeout())
		}
		for _, command := range commands {
			result, err := e.runUnitCommand(ctx, command)
			if err != nil {
				return fmt.Errorf("rollback %s: %w", command.Name, err)
			}
			if !commandSucceeded(command, result) {
				return fmt.Errorf("rollback %w", commandFailure(command, result))
			}
		}
		if err := e.verifyUnits(ctx, commandUnits(commands)); err != nil {
			return fmt.Errorf("rollback %w", err)
		}
	}
	return nil
}

func (e Executor) markRollbackFailed(status generation.ConfigApplyStatus, target string, cause, rollbackErr, statusErr error) (generation.ConfigApplyStatus, Outcome, error) {
	status, markErr := generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseFailed, e.now())
	status.Rollback = &generation.ConfigApplyRollback{
		TargetGenerationID: target,
		Result:             generation.ConfigApplyActionFailed,
		Reason:             generation.RedactConfigApplyMessage(rollbackErr.Error()),
	}
	if err := errors.Join(markErr, e.writeStatus(status)); err != nil {
		statusErr = err
	}
	return status, OutcomeRollbackFailed, withStatusError(fmt.Errorf("%w; rollback failed: %w", cause, rollbackErr), statusErr)
}

func (e Executor) writeStatus(status generation.ConfigApplyStatus) error {
	if strings.TrimSpace(e.StatusPath) == "" {
		return nil
	}
	if e.statusWriter != nil {
		return e.statusWriter(e.StatusPath, status)
	}
	return generation.WriteConfigApplyStatus(e.StatusPath, status)
}

func (e Executor) timeout() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return 30 * time.Second
}

func (e Executor) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now().UTC()
}

func withDefaults(commands []Command, timeout time.Duration) []Command {
	copied := make([]Command, 0, len(commands))
	for _, command := range commands {
		if command.Timeout == 0 {
			command.Timeout = timeout
		}
		copied = append(copied, command)
	}
	return copied
}

func validateBoundedCommand(command Command) error {
	if len(command.Argv) == 0 {
		return fmt.Errorf("bounded live action %q argv is required", command.Name)
	}
	program := filepath.Base(command.Argv[0])
	if forbiddenPrograms[program] {
		return fmt.Errorf("bounded live action %q may not run %s", command.Name, program)
	}
	for _, arg := range command.Argv {
		if strings.Contains(filepath.ToSlash(arg), "/etc/kubernetes") {
			return fmt.Errorf("bounded live action %q may not mutate /etc/kubernetes", command.Name)
		}
	}
	return nil
}

func commandFailure(command Command, result CommandResult) error {
	if command.ExpectedStdout != "" && result.ExitStatus == 0 && strings.TrimSpace(result.Stdout) != command.ExpectedStdout {
		if strings.HasPrefix(command.Name, "systemd-units-") {
			return fmt.Errorf("%s: systemd dependency transaction did not complete; inspect 'systemctl --failed' and the affected units' journal", command.Name)
		}
		return fmt.Errorf("%s returned %q, want %q", command.Name, strings.TrimSpace(result.Stdout), command.ExpectedStdout)
	}
	output := strings.TrimSpace(result.Stderr)
	if output == "" {
		output = strings.TrimSpace(result.Stdout)
	}
	if output == "" {
		output = fmt.Sprintf("exit status %d", result.ExitStatus)
	}
	return fmt.Errorf("%s exited %d: %s", command.Name, result.ExitStatus, generation.RedactConfigApplyMessage(output))
}

func commandSucceeded(command Command, result CommandResult) bool {
	if command.ExpectedStdout != "" && strings.TrimSpace(result.Stdout) != command.ExpectedStdout {
		return false
	}
	if result.ExitStatus == 0 {
		return true
	}
	for _, status := range command.SuccessExitStatuses {
		if result.ExitStatus == status {
			return true
		}
	}
	return false
}

var forbiddenPrograms = map[string]bool{
	"apt":           true,
	"apt-get":       true,
	"apk":           true,
	"argocd":        true,
	"calicoctl":     true,
	"cilium":        true,
	"dnf":           true,
	"flux":          true,
	"helm":          true,
	"kubeadm":       true,
	"kubectl":       true,
	"nix":           true,
	"nix-env":       true,
	"nixos-rebuild": true,
	"pacman":        true,
	"rpm":           true,
	"yum":           true,
	"zypper":        true,
}
