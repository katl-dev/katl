// Package boothealth reads health for the running KatlOS boot.
package boothealth

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/linkrecovery"
	"github.com/katl-dev/katl/internal/managementnetwork"
	"github.com/katl-dev/katl/internal/recoverynetwork"
	"github.com/katl-dev/katl/internal/systemdisk"
	"github.com/katl-dev/katl/internal/systemdunit"
)

type Reader struct {
	Root        string
	RunCommand  func(context.Context, []string) ([]byte, error)
	ReadNetwork func(context.Context) ([]byte, error)
	// ReadStateVolume reads what backs /var; nil reads it from the kernel
	// below Root.
	ReadStateVolume func() (systemdisk.StateVolume, error)
	// TPMCannotUnlock reports that the TPM was asked in this boot to open the
	// encrypted device and could not; nil leaves the TPM unasked.
	TPMCannotUnlock func(ctx context.Context, device string) bool
}

func (r Reader) systemctl(ctx context.Context, args ...string) ([]byte, error) {
	argv := append([]string{"/usr/bin/systemctl"}, args...)
	if r.RunCommand != nil {
		return r.RunCommand(ctx, argv)
	}
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
}

// Settling reports whether boot health still has a systemd start job.
func (r Reader) Settling(ctx context.Context) bool {
	run, _, _ := r.readBootHealthRun(ctx)
	return run == bootHealthRunSettling
}

const (
	bootHealthUnit          = "katl-boot-health.service"
	bootCompleteTarget      = "katl-boot-complete.target"
	bootHealthSettledTarget = systemdunit.BootHealthSettledTarget
	volumesActivateUnit     = "katl-volumes-activate.service"
	bootLinkWaitUnit        = "katl-boot-link-wait.service"
	generationActivateUnit  = "katl-generation-activate.service"

	unfinishedDiagnostic = bootHealthUnit + " has not finished for this boot; inspect the units it requires"
	activationFailure    = "Generation activation failed (" + generationActivateUnit + "), so the selected generation's extensions and configuration are not active"
)

// bootHealthRun is boot health's progress in the running boot. systemd unit
// state is boot-scoped, so it cannot describe an earlier boot.
type bootHealthRun int

const (
	// bootHealthRunUnknown means systemd did not describe the units, as on a
	// host that is not running KatlOS.
	bootHealthRunUnknown bootHealthRun = iota
	// bootHealthRunSettling means the settle target still has a start job.
	bootHealthRunSettling
	// bootHealthRunStalled means the settle target gave up waiting while boot
	// health is still queued or running.
	bootHealthRunStalled
	// bootHealthRunSkipped means boot health's start job finished without
	// running it, typically because a required unit failed.
	bootHealthRunSkipped
	// bootHealthRunWaiting means boot health exited and the success barrier is
	// still queued behind the link wait.
	bootHealthRunWaiting
	bootHealthRunFailed
	bootHealthRunSucceeded
)

// Volume activation is independent of the generation's boot health check.
// Generation activation fails boot health only through the extension units
// that require it, so it is not one of boot health's direct requirements. Both
// failures are reported whatever boot health's progress.
func (r Reader) readBootHealthRun(ctx context.Context) (run bootHealthRun, volumesFailed, activationFailed bool) {
	output, err := r.systemctl(ctx, "show", bootHealthSettledTarget, bootHealthUnit, bootCompleteTarget, volumesActivateUnit, generationActivateUnit, bootLinkWaitUnit, "--property=Id,LoadState,ActiveState,Job")
	if err != nil {
		return bootHealthRunUnknown, false, false
	}
	units := systemdUnitProperties(output)
	settled, health, complete, wait := units[bootHealthSettledTarget], units[bootHealthUnit], units[bootCompleteTarget], units[bootLinkWaitUnit]
	volumesFailed = units[volumesActivateUnit]["ActiveState"] == "failed"
	activationFailed = units[generationActivateUnit]["ActiveState"] == "failed"
	switch {
	case settled["LoadState"] != "loaded":
		return bootHealthRunUnknown, false, activationFailed
	case settled["Job"] != "":
		return bootHealthRunSettling, false, activationFailed
	case health["ActiveState"] == "failed":
		return bootHealthRunFailed, volumesFailed, activationFailed
	// An inactive oneshot does not show whether it ran; the target it orders
	// before becomes active only after it succeeds.
	case complete["ActiveState"] == "active":
		return bootHealthRunSucceeded, volumesFailed, activationFailed
	case health["Job"] != "" || health["ActiveState"] == "activating":
		return bootHealthRunStalled, volumesFailed, activationFailed
	// Boot health exited without failing, so a queued success barrier is
	// held by a unit that has not finished, whichever phase the wait unit is
	// in when its own properties are read. A boot health that did not run
	// has no barrier job because its failed dependency cancelled it.
	case complete["Job"] != "" || wait["Job"] != "" || wait["ActiveState"] == "activating":
		return bootHealthRunWaiting, volumesFailed, activationFailed
	default:
		return bootHealthRunSkipped, volumesFailed, activationFailed
	}
}

func systemdUnitProperties(output []byte) map[string]map[string]string {
	units := map[string]map[string]string{}
	var current map[string]string
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			current = nil
			continue
		}
		if current == nil {
			current = map[string]string{}
		}
		current[key] = strings.TrimSpace(value)
		if key == "Id" {
			units[current[key]] = current
		}
	}
	return units
}

func (r Reader) failedBootHealthDependencies(ctx context.Context) []string {
	requires, err := r.systemctl(ctx, "show", "--property=Requires", "--value", bootHealthUnit)
	required := strings.Fields(string(requires))
	if err != nil || len(required) == 0 {
		return nil
	}
	states, _ := r.systemctl(ctx, append([]string{"show", "--property=Id,ActiveState", "--"}, required...)...)
	// systemctl can report a missing unit alongside properties of loaded units.
	var failed []string
	for unit, properties := range systemdUnitProperties(states) {
		if properties["ActiveState"] == "failed" {
			failed = append(failed, unit)
		}
	}
	slices.Sort(failed)
	return failed
}

// Read refines the persisted boot health, which can describe an
// earlier boot of the same generation, with this boot's systemd state.
func (r Reader) Read(ctx context.Context) Status {
	health := ReadPersisted(r.Root)
	if health.SelectedGenerationID == "" {
		return health
	}
	run, volumesFailed, activationFailed := r.readBootHealthRun(ctx)
	var failedDependencies []string
	var dependenciesRead bool
	failedRequired := func() []string {
		if !dependenciesRead {
			failedDependencies, dependenciesRead = r.failedBootHealthDependencies(ctx), true
		}
		return failedDependencies
	}
	var diagnostics []string
	if health.State == Failed || health.State == Unknown {
		diagnostics = append(diagnostics, health.Diagnostic)
	}
	switch run {
	case bootHealthRunUnknown:
		health.State = Unknown
		diagnostics = append(diagnostics, "cannot read boot health for this boot from systemd")
		health.Diagnostic = strings.Join(diagnostics, ". ")
	case bootHealthRunSettling:
		health.State = Pending
		health.Diagnostic = "boot health is running for this boot"
	case bootHealthRunStalled:
		health.State = Pending
		health.Diagnostic = unfinishedDiagnostic
	}
	const volumesDiagnostic = volumesActivateUnit + " failed in this boot, so volumes are unmounted. See the volume status and boot journal"
	if volumesFailed {
		diagnostics = append(diagnostics, volumesDiagnostic)
	}
	// A wait is this boot's outcome only once boot health ran and passed; a
	// failure of boot health or of a unit it requires reports as before.
	waitReported := false
	if wait, waited, err := generation.ReadLinkWait(r.Root); err == nil && waited && wait.State != generation.LinkWaitConfirmed &&
		(run == bootHealthRunWaiting || run == bootHealthRunSkipped) && len(failedRequired()) == 0 {
		waitReported = true
		health.LinkWait, health.Guided = true, true
		// Without a readable selection the text omits the next boot.
		selection, _ := generation.ReadBootSelection(r.Root)
		switch {
		case wait.State == generation.LinkWaitWithdrawn:
			health.State, health.Diagnostic = Unhealthy, wait.Describe(selection)
		case run == bootHealthRunWaiting:
			health.State, health.Diagnostic = Pending, wait.Describe(selection)
		default:
			health.State = Failed
			health.Diagnostic = "the management-link wait stopped; inspect 'journalctl -b -u katl-boot-link-wait', then run 'katlctl node reboot <node>'"
		}
		diagnostics = append(diagnostics, health.Diagnostic)
	}
	if run == bootHealthRunWaiting && !waitReported {
		// The barrier is queued behind the wait unit, which has not recorded
		// this boot's wait yet. Boot health exited without failing, so it is
		// unfinished unless a unit it requires failed: then it did not run.
		if len(failedRequired()) == 0 {
			health.State, health.Diagnostic = Pending, unfinishedDiagnostic
		} else {
			run = bootHealthRunSkipped
		}
	}
	activationReported := false
	if !waitReported && (run == bootHealthRunFailed || run == bootHealthRunSkipped) {
		const repair = ". Fix the cause, for example with 'katlctl cluster apply', then run 'katlctl node reboot <node>'"
		unitDiagnostic := bootHealthUnit + " failed in this boot"
		if run == bootHealthRunSkipped {
			unitDiagnostic = bootHealthUnit + " did not run in this boot"
		}
		if activationFailed {
			unitDiagnostic += ". " + r.ActivationGuidance()
			activationReported = true
		} else if failed := failedRequired(); len(failed) > 0 {
			unitDiagnostic += ". Required units failed: " + strings.Join(failed, ", ") + ". Run 'systemctl --failed' on the node" + repair
		} else {
			unitDiagnostic += ". Inspect 'journalctl -b -u katl-boot-health' on the node" + repair
		}
		diagnostics = append(diagnostics, unitDiagnostic)
	}
	if volumesFailed || !waitReported && (run == bootHealthRunFailed || run == bootHealthRunSkipped) {
		health.State, health.Guided = Failed, false
		health.Diagnostic = strings.Join(diagnostics, ". ")
	}
	// A first boot that failed on an interface the node does not have cannot be
	// repaired by the configuration apply the failure text above suggests.
	if !waitReported && !activationFailed && (run == bootHealthRunFailed || run == bootHealthRunSkipped) && len(failedRequired()) == 0 {
		if absent := r.absentFirstBootLinks(ctx); absent != "" {
			health.Diagnostic = "management network unavailable: " + absent + ". " + generation.ReinstallForAbsentLink
			if volumesFailed {
				health.Diagnostic = AppendSentence(health.Diagnostic, volumesDiagnostic)
			}
			health.Guided = true
		}
	}
	if run == bootHealthRunSucceeded && health.State == Healthy {
		// A live observation reports reachability without changing boot selection.
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		observation, err := managementnetwork.Observe(probeCtx, r.networkReader())
		switch {
		case err != nil:
			health.State = Unknown
			health.Diagnostic = "cannot read management link state from systemd-networkd: " + err.Error()
		case !observation.Ready:
			health.State = Unhealthy
			reason := observation.Reason
			if absent := managementnetwork.AbsentLinks(r.Root, observation.PresentNames); absent != "" {
				reason = absent + ". " + reason
			}
			health.Diagnostic = "management network unavailable: " + reason +
				". Check the link and the node's network configuration, then run 'katlctl node status <node>' again"
			health.Guided = true
		}
	}
	if activationFailed {
		health.ActivationFailure, health.Guided = activationFailure, true
		if !activationReported {
			health.Diagnostic = AppendSentence(health.Diagnostic, r.ActivationGuidance())
		}
	}
	health = r.withStateEncryption(ctx, health)
	health = withRecoveryNetwork(health, r.Root)
	health.Diagnostic = withLinkRecovery(health.Diagnostic, r.Root, activationFailed)
	return health
}

// The cluster rebuild that ActivationGuidance summarizes is owned by
// replaceCluster in cmd/katlctl/move_remedy.go. The agent cannot call it, so
// keep these a static summary of its steps.
const (
	rebuildLoss  = "Rebuilding discards all Kubernetes and etcd state and replaces every node's system disk, workers included"
	rebuildSteps = "boot every node from installer media, then run 'katlctl install apply --config cluster.yaml', 'katlctl context save --config cluster.yaml' and 'katlctl cluster bootstrap --config cluster.yaml'"
)

// ActivationGuidance follows a failed generation activation with the commands
// that work then. With an unreadable boot selection record, the persisted
// diagnostic names the repair, which is the only change the node accepts.
func (r Reader) ActivationGuidance() string {
	logs := activationFailure + ". Run 'katlctl node logs <node> --unit katl-generation-activate' to see why. "
	if _, err := generation.ReadBootSelection(r.Root); err != nil {
		return strings.TrimSuffix(logs, ". ")
	}
	return logs + "While activation has failed, live changes, upgrades and bootstrap are refused; rerun a configuration change with '--mode next-boot'. " +
		"To recover, run 'katlctl node generations list <node>'. If it lists an earlier healthy generation, run 'katlctl node generations select GENERATION <node>', then 'katlctl node reboot <node>'. " +
		"If the cause has gone, 'katlctl node reboot <node>' is enough. " +
		"Otherwise, for a node that has booted healthy before, whether or not it has joined Kubernetes, remove the cause in cluster.yaml, run 'katlctl cluster apply --config cluster.yaml --node <node> --mode next-boot', then 'katlctl node reboot <node> --config cluster.yaml'; if the node answers away from its management.address, add '--endpoint ADDRESS' to both. " +
		"If that cannot repair it, or its first boot never became healthy, reinstall it by booting installer media and running 'katlctl install apply --config cluster.yaml --node <node>'. " +
		"First remove a node that has joined Kubernetes with 'katlctl node wipe <node> --config cluster.yaml --kubeconfig kubeconfig' ('--plan' previews it; add '--endpoint ADDRESS' at another address), and after the reinstall run 'katlctl context save --config cluster.yaml' and 'katlctl node join <node> --config cluster.yaml'. " +
		"katlctl refuses to wipe the only control plane, or one of two whose etcd member is down; if such a node cannot be repaired in place, katlctl cannot keep the cluster. " +
		rebuildLoss + ": run 'katlctl cluster wipe --config cluster.yaml --all' ('--plan' previews it), " + rebuildSteps + ". " +
		"'katlctl cluster wipe' reaches a node only at its management.address, so for a node at another address set that field to it for the wipe and restore it before 'install apply'"
}

// absentFirstBootLinks describes the interfaces that keep an unproven first
// boot's management network unready because the node does not have them.
func (r Reader) absentFirstBootLinks(ctx context.Context) string {
	selection, err := generation.ReadBootSelection(r.Root)
	if err != nil || !selection.FirstBootUnproven() {
		return ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	observation, err := managementnetwork.Observe(probeCtx, r.networkReader())
	if err != nil || observation.Ready {
		return ""
	}
	return managementnetwork.AbsentLinks(r.Root, observation.PresentNames)
}

func (r Reader) networkReader() func(context.Context) ([]byte, error) {
	if r.ReadNetwork != nil {
		return r.ReadNetwork
	}
	return managementnetwork.ReadState
}

// withRecoveryNetwork reports that this boot's network configuration came from
// katl-recovery-network.service. The recovery network never reads as healthy.
func withRecoveryNetwork(health Status, root string) Status {
	state, found, err := recoverynetwork.Read(root)
	var description string
	switch {
	case err != nil:
		description = err.Error()
	case found:
		description = state.Description()
	default:
		return health
	}
	if health.State == Healthy {
		health.State = Unhealthy
	}
	health.Diagnostic = AppendSentence(health.Diagnostic, description)
	return health
}

// AppendSentence joins two parts of a diagnostic, either of which may be empty.
func AppendSentence(diagnostic, sentence string) string {
	if diagnostic == "" {
		return sentence
	}
	if sentence == "" {
		return diagnostic
	}
	return diagnostic + ". " + sentence
}

// withLinkRecovery adds this boot's link reconfigurations, whatever their
// outcome, so node status reports them even once the link is online. One not
// recorded as successful goes first: its link may be why the node cannot be
// reached, and the console may cut the end of a long diagnostic.
func withLinkRecovery(diagnostic, root string, activationFailed bool) string {
	records, err := linkrecovery.Read(filepath.Join(root, linkrecovery.Dir))
	if err != nil {
		return AppendSentence(diagnostic, err.Error())
	}
	var unconfirmed, reconfigured []linkrecovery.Record
	for _, record := range records {
		if record.Outcome == linkrecovery.Reconfigured {
			reconfigured = append(reconfigured, record)
		} else {
			unconfirmed = append(unconfirmed, record)
		}
	}
	if activationFailed && len(unconfirmed) > 0 {
		// The first link's next step and the activation failure need to be
		// visible before details such as the unbounded reconfigure error.
		lead, detail := unconfirmed[0].Description()
		diagnostic = AppendSentence(lead, diagnostic)
		diagnostic = AppendSentence(diagnostic, detail)
		diagnostic = AppendSentence(diagnostic, linkrecovery.Summary(unconfirmed[1:]))
	} else {
		diagnostic = AppendSentence(linkrecovery.Summary(unconfirmed), diagnostic)
	}
	return AppendSentence(diagnostic, linkrecovery.Summary(reconfigured))
}
