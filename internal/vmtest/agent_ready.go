package vmtest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	agentReadyTarget = "katl-vmtest-agent-ready.target"

	// agentBootBound ends a wait in which PID 1 reports no boot outcome. It
	// stays above the guest's own verdict on a stalled mount, which is its
	// device, unit start and unit stop timeouts in turn.
	agentBootBound = 5 * time.Minute
)

// awaitAgent is the one way to reach a booting guest's agent. It waits for the
// guest's PID 1 to report the agent target and then runs attempt once. cursor
// is the notify event count from before the awaited boot started. rebooting
// says that the previous boot is still running at the cursor.
func (h *VMHandle) awaitAgent(ctx context.Context, cursor int, rebooting bool, attempt func(context.Context) error) error {
	err := h.notify.awaitAgentReady(ctx, h.done, cursor, rebooting)
	if err == nil {
		attemptCtx, cancel := context.WithTimeout(ctx, defaultAgentRequestTimeout)
		defer cancel()
		err = attempt(attemptCtx)
	}
	if err != nil {
		h.captureBootEvidence(ctx, err)
	}
	return err
}

// dialHealthyAgent connects to an agent and confirms that it answers.
func dialHealthyAgent(ctx context.Context, plan VSockPlan, transcript string) (*AgentClient, error) {
	client, err := DialAgent(ctx, plan.GuestCID, plan.Port, transcript)
	if err != nil {
		return nil, err
	}
	if _, err := client.Health(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("vmtest agent health failed: %w", err)
	}
	return client, nil
}

// awaitAgentReady returns once PID 1 reports the agent target. It fails as
// soon as the boot reaches any other outcome. While rebooting, reports are
// ignored up to the previous boot's shutdown, which restarts the bound.
func (r *notifyRecorder) awaitAgentReady(ctx context.Context, vmDone <-chan struct{}, cursor int, rebooting bool) error {
	if r == nil {
		return missingNotifyListener(nil)
	}
	started := time.Now()
	bound := time.NewTimer(agentBootBound)
	defer bound.Stop()
	var targets []string
	exited := false
	for {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		events, change := r.since(cursor)
		cursor += len(events)
		for _, event := range events {
			if rebooting {
				if event.Shutdown != "" {
					rebooting = false
					started = time.Now()
					bound.Reset(agentBootBound)
				}
				continue
			}
			var outcome string
			switch {
			case event.UnitActive == agentReadyTarget:
				return nil
			case event.Ready:
				outcome = "READY=1"
			case event.Shutdown != "":
				outcome = "X_SYSTEMD_SHUTDOWN=" + event.Shutdown
			case event.UnitActive == "multi-user.target", event.UnitActive == "emergency.target", event.UnitActive == "rescue.target":
				outcome = event.UnitActive
			}
			if outcome != "" {
				return fmt.Errorf("guest agent not ready: PID 1 reported %s before %s after %s; targets reached: %s",
					outcome, agentReadyTarget, time.Since(started).Round(time.Millisecond), listTargets(targets))
			}
			if strings.HasSuffix(event.UnitActive, ".target") {
				targets = append(targets, event.UnitActive)
			}
		}
		awaited := agentReadyTarget
		if rebooting {
			awaited = "the previous boot's shutdown"
		}
		if exited {
			return fmt.Errorf("guest agent not ready: domain exited after %s while waiting for %s; targets reached: %s",
				time.Since(started).Round(time.Millisecond), awaited, listTargets(targets))
		}
		select {
		case <-change:
		case <-vmDone:
			// Read what PID 1 reported before the exit.
			exited = true
		case <-bound.C:
			last := "none"
			if len(targets) > 0 {
				last = targets[len(targets)-1]
			}
			return fmt.Errorf("guest agent not ready: no boot outcome after %s while waiting for %s; last target: %s",
				time.Since(started).Round(time.Millisecond), awaited, last)
		case <-ctx.Done():
		}
	}
}

func listTargets(targets []string) string {
	if len(targets) == 0 {
		return "none"
	}
	return strings.Join(targets, ", ")
}

func missingNotifyListener(cause error) error {
	detail := "agent readiness comes only from the guest's systemd notifications over host vsock"
	if cause != nil {
		detail += ": " + cause.Error()
	}
	return PrereqError{Missing: []MissingPrerequisite{{Name: "systemd notify listener", Detail: detail}}}
}

// bootEvidence is the host's view of a guest whose agent startup failed.
type bootEvidence struct {
	CapturedAt time.Time          `json:"capturedAt"`
	Failure    string             `json:"failure"`
	IOPressure string             `json:"ioPressure,omitempty"`
	BlockStats []blockStatsSample `json:"blockStats,omitempty"`
	Errors     []string           `json:"errors,omitempty"`
}

type blockStatsSample struct {
	At    time.Time  `json:"at"`
	Stats blockStats `json:"stats"`
}

// captureBootEvidence records host I/O pressure and two samples of the
// domain's block counters beside the serial log. It must run before the domain
// is destroyed, and outlives a cancelled run context for that reason.
func (h *VMHandle) captureBootEvidence(ctx context.Context, failure error) {
	evidence := bootEvidence{CapturedAt: time.Now().UTC(), Failure: failure.Error()}
	if pressure, err := h.runner.probe.withDefaults().readFile("/proc/pressure/io"); err != nil {
		evidence.Errors = append(evidence.Errors, err.Error())
	} else {
		evidence.IOPressure = string(pressure)
	}
	if h.blockStats != nil {
		for sample := range 2 {
			if sample > 0 {
				time.Sleep(blockStatsInterval)
			}
			sampleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blockStatsTimeout)
			stats, err := h.blockStats.blockStats(sampleCtx)
			cancel()
			if err != nil {
				evidence.Errors = append(evidence.Errors, err.Error())
				continue
			}
			evidence.BlockStats = append(evidence.BlockStats, blockStatsSample{At: time.Now().UTC(), Stats: stats})
		}
	}
	path, err := writeBootEvidence(h.Plan.SerialLog, evidence)
	if err != nil {
		fmt.Fprintf(os.Stderr, "vmtest boot evidence: %v\n", err)
		return
	}
	fmt.Fprintf(os.Stderr, "vmtest boot evidence: %s\n", path)
}

// writeBootEvidence keeps every capture of a run: diagnostics that reconnect
// after a failure must not replace the first one.
func writeBootEvidence(serialLog string, evidence bootEvidence) (string, error) {
	name := strings.TrimSuffix(filepath.Base(serialLog), ".log") + "-boot-evidence-*.json"
	file, err := os.CreateTemp(filepath.Dir(serialLog), name)
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return file.Name(), writeJSON(file.Name(), evidence)
}
