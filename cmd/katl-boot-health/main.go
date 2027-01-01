package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/deadline"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/linkrecovery"
	"github.com/katl-dev/katl/internal/managementnetwork"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "katl-boot-health: %v\n", err)
		os.Exit(1)
	}
}

// run exits successfully on a failed boot only when the owner requested the
// trial's one reboot: the recovery and deadline units reboot on success.
func run(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("katl-boot-health", flag.ContinueOnError)
	root := flags.String("root", "/", "runtime root containing /var/lib/katl")
	cmdline := flags.String("cmdline", "/proc/cmdline", "kernel command line path")
	result := flags.String("result", generation.BootHealthSuccess, "boot health result: success, failure, or timeout")
	reason := flags.String("reason", "", "boot health transition reason")
	awaitLink := flags.Bool("await-link", false, "wait on this boot for the management link that boot health is waiting for")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if stdout == nil {
		stdout = io.Discard
	}

	data, err := os.ReadFile(*cmdline)
	if err != nil {
		return fmt.Errorf("read kernel command line: %w", err)
	}
	commandLine := string(data)
	selected, err := generation.SelectedGenerationFromCommandLine(commandLine)
	if err != nil {
		return err
	}
	requestedResult := strings.TrimSpace(*result)
	requestedReason := strings.TrimSpace(*reason)
	if *awaitLink {
		return awaitManagementLink(ctx, *root, commandLine, selected, requestedReason, stdout)
	}

	switch requestedResult {
	case generation.BootHealthSuccess:
		// Once a wait exists, the link-wait service owns this boot's outcome.
		if wait, waited, err := readLinkWait(*root); err != nil {
			return err
		} else if waited {
			if wait.Final() {
				return endedWait(stdout, *root, wait)
			}
			printWaiting(stdout, *root, wait)
			return nil
		}
		_, selectedStatus, err := generation.ReadGeneration(*root, selected)
		if err != nil {
			return err
		}
		// A network outage cannot invalidate a generation already proven healthy.
		if !generation.IsKnownGood(selectedStatus) {
			if err := waitForManagementNetwork(ctx); err != nil {
				if began, err := beginLinkWait(*root, commandLine, err, stdout); began || err != nil {
					return err
				}
				failure := "management network unavailable: " + err.Error()
				var expiry *managementExpiry
				if errors.As(err, &expiry) && expiry.observation != nil {
					if absent := managementnetwork.AbsentLinks(*root, expiry.observation.PresentNames); absent != "" {
						failure += "; " + absent
					}
				}
				if errors.Is(err, errManagementDeadlineNotArmed) {
					// Without its deadline the link check never ran, so the
					// trial is unproven rather than offline.
					failure = err.Error()
				}
				// Only a unit that reboots on success may spend the trial's
				// reboot, so katl-boot-recovery.service decides the failure.
				fmt.Fprintf(stdout, "katl-boot-health generation=%s result=%s reason=%q\n", selected, generation.BootHealthFailure, failure)
				return errors.New(failure)
			}
		}
		mover, err := newBootOwner(*root, commandLine)
		if err != nil {
			return err
		}
		record, err := mover.ConfirmBoot(requestedReason)
		if err != nil {
			return err
		}
		if record.Superseded {
			return reportSupersededWait(stdout, *root)
		}
		if record.ReportOnly {
			// The deadline already failed this boot's trial; the failure stands.
			printResult(stdout, record)
			return fmt.Errorf("generation %s already failed its boot trial on this boot, so this health success changes nothing. The boot default is generation %s and generation %s is selected for the next boot. See 'katlctl node status <node>'", record.GenerationID, record.DefaultGeneration, record.NextBootGeneration)
		}
		disarm(ctx)
		if err := markConfigApplyBootActive(*root, selected, bootHealthClock()); err != nil {
			return err
		}
		printResult(stdout, record)
		return nil
	case generation.BootHealthFailure, generation.BootHealthTimeout:
		mover, err := newBootOwner(*root, commandLine)
		if err != nil {
			return err
		}
		record, err := mover.FailTrial(requestedReason)
		if err != nil {
			return err
		}
		record.Result = requestedResult
		printResult(stdout, record)
		if record.FallbackProblem != "" {
			fmt.Fprintln(stdout, record.FallbackProblem)
		}
		if record.ReportOnly {
			return reportOnly(record)
		}
		disarm(ctx)
		if record.RebootRequested {
			return nil
		}
		return resolvedWithoutReboot(record)
	default:
		return fmt.Errorf("boot health result must be success, failure, or timeout")
	}
}

func printResult(stdout io.Writer, record generation.BootHealthResult) {
	fmt.Fprintf(
		stdout, "katl-boot-health generation=%s result=%s default=%s promoted=%t failed=%t recoveryRequired=%t rebootRequested=%t\n",
		record.GenerationID, record.Result, record.DefaultGeneration, record.Promoted, record.Failed, record.RecoveryRequired, record.RebootRequested,
	)
	if record.LoaderDefaultProblem != "" {
		fmt.Fprintln(stdout, record.LoaderDefaultProblem)
	}
}

// reportOnly describes a failed boot that no trial is bound to. Boot state is
// unchanged, so the operator fixes the cause and reboots.
func reportOnly(record generation.BootHealthResult) error {
	if record.KnownGood {
		return fmt.Errorf("running generation %s stays known-good. The boot default is generation %s. "+
			"Generation %s is selected for the next boot. No automatic reboot. "+
			"See 'katlctl node status <node>', 'katlctl node generations list <node>' and 'systemctl --failed'. "+
			"Use the node console or out-of-band access if remote management is unreachable. "+
			"Fix the cause, for example with 'katlctl cluster apply', then run 'katlctl node reboot <node>'",
			record.GenerationID, record.DefaultGeneration, record.NextBootGeneration)
	}
	return fmt.Errorf("generation %s has not passed boot health and no boot trial is pending, so boot state is unchanged. "+
		"The boot default is generation %s. Generation %s is selected for the next boot. No automatic reboot. "+
		"See 'katlctl node status <node>' and 'systemctl --failed'. "+
		"Use the node console or out-of-band access if remote management is unreachable. "+
		"Fix the cause, then run 'katlctl node reboot <node>'",
		record.GenerationID, record.DefaultGeneration, record.NextBootGeneration)
}

// resolvedWithoutReboot describes a failed trial whose reboot is unavailable.
func resolvedWithoutReboot(record generation.BootHealthResult) error {
	if record.RecoveryRequired {
		return fmt.Errorf("generation %s failed boot health and no fallback could be used, so it stays the boot default and recovery is required. No automatic reboot. %s", record.GenerationID, generation.RecoveryGuidance)
	}
	return fmt.Errorf("generation %s failed boot health and generation %s is the boot default. "+
		"The trial's automatic reboot was already used, so no automatic reboot follows. "+
		"Run 'katlctl node reboot <node>' to boot generation %s", record.GenerationID, record.DefaultGeneration, record.NextBootGeneration)
}

// disarm stops the boot trial deadline once the owner decided the boot. A
// failure leaves the timer to expire into the owner's report.
func disarm(ctx context.Context) {
	if err := disarmBootTrial(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "katl-boot-health: stop the boot trial deadline: %v\n", err)
	}
}

// bootOwner is the boot-state owner's health decisions; run maps each
// outcome to an exit status.
type bootOwner interface {
	ConfirmBoot(reason string) (generation.BootHealthResult, error)
	FailTrial(reason string) (generation.BootHealthResult, error)
	BeginLinkWait(reason string, links []string, absent string) (generation.LinkWait, bool, error)
	UpdateLinkWait(reason string, links []string, absent string) (generation.LinkWait, error)
	EndLinkWait(problem string) (generation.LinkWait, error)
}

var (
	newBootOwner = func(root, commandLine string) (bootOwner, error) {
		return generation.NewBootMover(root, generation.BootMoverOptions{CommandLine: commandLine})
	}
	disarmBootTrial = deadline.DisarmBootTrial
	readLinkWait    = generation.ReadLinkWait
)

// beginLinkWait asks the owner to let this boot wait for its management link
// after the deadline expired with offline links. It reports false, leaving
// the failure to the caller, when the expiry or the boot does not qualify.
func beginLinkWait(root, commandLine string, cause error, stdout io.Writer) (bool, error) {
	var expiry *managementExpiry
	if !errors.As(cause, &expiry) || !expiry.waitable() {
		return false, nil
	}
	mover, err := newBootOwner(root, commandLine)
	if err != nil {
		return false, err
	}
	wait, began, err := mover.BeginLinkWait(expiry.observation.Reason, expiry.observation.OfflineLinks,
		managementnetwork.AbsentLinks(root, expiry.observation.PresentNames))
	if err != nil || !began {
		return false, err
	}
	printWaiting(stdout, root, wait)
	return true, nil
}

func printWaiting(stdout io.Writer, root string, wait generation.LinkWait) {
	fmt.Fprintf(stdout, "katl-boot-health generation=%s result=waiting reason=%q\n", wait.GenerationID, describeLinkWait(root, wait))
}

// awaitManagementLink retries the management link while this boot waits for
// it, one networkd observation per attempt and one retry deadline between
// attempts. It returns once the owner confirmed or withdrew the wait.
func awaitManagementLink(ctx context.Context, root, commandLine, selected, reason string, stdout io.Writer) error {
	wait, waited, err := readLinkWait(root)
	if err != nil || !waited {
		return err
	}
	if wait.Final() {
		return endedWait(stdout, root, wait)
	}
	mover, err := newBootOwner(root, commandLine)
	if err != nil {
		return err
	}
	lastReadError := ""
	for {
		observation, err := managementnetwork.Observe(ctx, readNetworkctlState)
		switch {
		case err != nil:
			// An unreadable state is no evidence: the wait keeps its text.
			if err.Error() != lastReadError {
				fmt.Fprintf(os.Stderr, "waiting for management link: %v\n", err)
				lastReadError = err.Error()
			}
			wait, err = mover.UpdateLinkWait("", nil, "")
		case observation.Ready:
			record, err := mover.ConfirmBoot(reason)
			if err != nil {
				return err
			}
			if record.Superseded {
				return reportSupersededWait(stdout, root)
			}
			if err := markConfigApplyBootActive(root, selected, bootHealthClock()); err != nil {
				return err
			}
			printResult(stdout, record)
			return nil
		default:
			wait, err = mover.UpdateLinkWait(observation.Reason, observation.OfflineLinks,
				managementnetwork.AbsentLinks(root, observation.PresentNames))
		}
		if err != nil {
			return err
		}
		if wait.Final() {
			return endedWait(stdout, root, wait)
		}
		if err := waitForRetry(ctx); err != nil {
			ended, endErr := mover.EndLinkWait("the management-link retry deadline failed: " + err.Error())
			if endErr != nil {
				return errors.Join(err, endErr)
			}
			return endedWait(stdout, root, ended)
		}
	}
}

func reportSupersededWait(stdout io.Writer, root string) error {
	wait, waited, err := readLinkWait(root)
	if err != nil {
		return err
	}
	if !waited || !wait.Final() {
		return errors.New("boot confirmation was superseded but the final management-link wait record is unavailable")
	}
	if wait.State == generation.LinkWaitConfirmed {
		// Another invocation already confirmed this boot.
		return nil
	}
	return endedWait(stdout, root, wait)
}

// endedWait reports a wait that ended on this boot. A withdrawn wait fails,
// which releases the units ordered after katl-boot-complete.target.
func endedWait(stdout io.Writer, root string, wait generation.LinkWait) error {
	text := describeLinkWait(root, wait)
	result := "success"
	switch {
	case wait.State == generation.LinkWaitConfirmed:
	case wait.WithdrawnBy != "":
		result = "superseded"
	default:
		result = generation.BootHealthFailure
	}
	fmt.Fprintf(stdout, "katl-boot-health generation=%s result=%s reason=%q\n", wait.GenerationID, result, text)
	if wait.State == generation.LinkWaitConfirmed {
		return nil
	}
	return errors.New(text)
}

func describeLinkWait(root string, wait generation.LinkWait) string {
	// Without a readable selection the text omits the next boot.
	selection, _ := generation.ReadBootSelection(root)
	return wait.Describe(selection)
}

// waitForRetry waits for one management-link retry deadline.
var waitForRetry = func(ctx context.Context) error {
	retryCtx, stop, err := deadline.Arm(ctx, deadline.ManagementLinkRetry, "")
	if err != nil {
		return err
	}
	defer stop()
	<-retryCtx.Done()
	if cause := context.Cause(retryCtx); !errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return nil
}

var errManagementDeadlineNotArmed = errors.New("management network deadline not armed")

var waitForManagementNetwork = func(ctx context.Context) error {
	healthCtx, stop, err := deadline.Arm(ctx, deadline.ManagementLink, "")
	if err != nil {
		return fmt.Errorf("%w: %w", errManagementDeadlineNotArmed, err)
	}
	defer stop()
	return awaitManagementNetwork(healthCtx)
}

// managementExpiry is an expired management deadline. observation is the last
// completed read before the expiry, or nil when that read failed.
type managementExpiry struct {
	reason      string
	observation *managementnetwork.Observation
}

func (e *managementExpiry) Error() string {
	return "configured management network deadline expired: " + e.reason
}

// waitable reports whether the boot may wait for the link: the last attempt
// completed and named the required links that are offline.
func (e *managementExpiry) waitable() bool {
	return e.observation != nil && !e.observation.Ready && len(e.observation.OfflineLinks) > 0
}

func awaitManagementNetwork(healthCtx context.Context) error {
	backoff := managementnetwork.PollBackoff()
	lastReason := "network state has not been observed"
	var last *managementnetwork.Observation
	for healthCtx.Err() == nil {
		// A completed online observation wins even if the read's context expired.
		observation, err := managementnetwork.Observe(healthCtx, readNetworkctlState)
		if err != nil {
			// A read the deadline cut short is no attempt; the one before it
			// is the last.
			if healthCtx.Err() != nil {
				break
			}
			lastReason, last = err.Error(), nil
		} else if observation.Ready {
			return nil
		} else {
			if lastReason != observation.Reason {
				fmt.Fprintf(os.Stderr, "waiting for management network: %s\n", observation.Reason)
			}
			lastReason, last = observation.Reason, &observation
		}
		timer := time.NewTimer(backoff.Next())
		select {
		case <-healthCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	cause := context.Cause(healthCtx)
	if !errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	// The link-recovery owner records any reconfiguration in this boot.
	if records, err := linkrecovery.Read(linkRecoveryDir); err != nil {
		lastReason += "; " + err.Error()
	} else if summary := linkrecovery.Summary(records); summary != "" {
		lastReason += "; " + summary
	}
	return &managementExpiry{reason: lastReason, observation: last}
}

var readNetworkctlState = managementnetwork.ReadState

var linkRecoveryDir = linkrecovery.Dir

func markConfigApplyBootActive(root, generationID string, now time.Time) error {
	path, err := generation.ConfigApplyStatusPath(root, generationID)
	if err != nil {
		return err
	}
	status, err := generation.ReadConfigApplyStatus(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if status.Phase != generation.ConfigApplyPhaseNextBoot {
		return nil
	}
	status, err = generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseActive, now)
	if err != nil {
		return err
	}
	status.HealthState = generation.HealthStateHealthy
	return generation.WriteConfigApplyStatus(path, status)
}

var bootHealthClock = func() time.Time {
	return time.Now().UTC()
}
