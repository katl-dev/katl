package vmtest

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDirectRuntimeVMTestAgentSmoke(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cmdline []string
		// outcome is the boot outcome that must end the agent wait. A boot
		// with none reaches its agent.
		outcome string
	}{
		{name: "healthy"},
		{
			name:    "agent-masked",
			cmdline: []string{"systemd.mask=katl-vmtest-agent.service"},
			outcome: "multi-user.target",
		},
		{
			// A mount of an unknown filesystem type fails local-fs.target.
			name:    "local-fs-failed",
			cmdline: []string{"systemd.mount-extra=tmpfs:/run/katl-vmtest-absent:katlnosuchfs"},
			outcome: "emergency.target",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "direct-runtime-vmtest-agent-" + tc.name
			worldRun, ok := directRuntimeWorldRunFor(t, name)
			if !ok {
				if !DefaultOptions().Enabled {
					t.Skip("set -katl.vmtest.run or KATL_VMTEST_RUN=1 to run direct runtime vmtest agent smoke")
				}
				_ = RequireWorld(t)
				return
			}
			scenario := Scenario{Name: name}
			result, err := worldRun.Runner.Plan(scenario)
			if err != nil {
				t.Fatalf("Plan() error = %v", err)
			}
			result = requirePlannedVMHost(t, worldRun.Runner, scenario, result, HostRequirements{
				Libvirt: true,
				KVM:     worldRun.Runner.options().KVM,
			})
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			config := worldRun.Config
			config.RequireVMTestAgent = true
			// The boot order and the local-fs.target failure need that
			// target in the boot.
			config.MountVar = true
			config.KernelCommandLine = tc.cmdline
			config.VM = VMConfig{
				Network: config.VM.Network,
				KVM:     worldRun.Runner.options().KVM,
				Timeout: 3 * time.Minute,
				VSock:   VSockConfig{Enabled: true},
				Agent:   AgentControlConfig{RequireHealth: true},
			}
			// The cases share one runtime root, so a domain preserved for
			// debugging would keep the next case from booting.
			result.Debug = nil

			vm, err := directRuntimeVM(result, config)
			if err != nil {
				t.Fatal(err)
			}
			result = VMRunner{}.RunWithVM(ctx, result, vm, func(handle *VMHandle) error {
				// A boot that fails need not print the serial signal, so only
				// the agent wait says how it ended.
				if tc.outcome != "" {
					return handle.CheckAgent()
				}
				if err := handle.WaitForExpectedSerial(); err != nil {
					return err
				}
				// An error, unlike t.Fatal, lets the runner stop the domain.
				if err := checkBootOrder(ctx, handle); err != nil {
					return err
				}
				if err := checkGuestBootVerdictWithinBound(ctx, handle); err != nil {
					return err
				}
				return checkGuestNestedKVM(ctx, handle)
			})
			if err := worldRun.Runner.Write(scenario, result); err != nil {
				t.Fatalf("Write() error = %v", err)
			}
			if tc.outcome == "" {
				requireInstalledRuntimeAgentHealth(t, result)
				return
			}
			want := "PID 1 reported " + tc.outcome + " before " + agentReadyTarget
			if result.Status != StatusFailed || !strings.Contains(result.FailureSummary, want) {
				t.Fatalf("Status = %q, failure = %q, want it to mention %q; run dir = %s", result.Status, result.FailureSummary, want, result.RunDir)
			}
		})
	}
}

// checkBootOrder waits for the boot's READY=1 and checks the order in which
// PID 1 reported the milestones before it.
func checkBootOrder(ctx context.Context, handle *VMHandle) error {
	want := []string{"local-fs.target", "basic.target", agentReadyTarget, "multi-user.target", "READY=1"}
	var got []string
	for cursor := 0; ; {
		events, change := handle.notify.since(cursor)
		cursor += len(events)
		for _, event := range events {
			if event.Ready {
				got = append(got, "READY=1")
				if !slices.Equal(got, want) {
					return fmt.Errorf("PID 1 reported %q, want %q", got, want)
				}
				return nil
			}
			if slices.Contains(want, event.UnitActive) {
				got = append(got, event.UnitActive)
			}
		}
		select {
		case <-change:
		case <-ctx.Done():
			return fmt.Errorf("PID 1 reported %q without READY=1: %w", got, context.Cause(ctx))
		}
	}
}

// checkGuestNestedKVM checks that a KVM guest on a host with nested KVM can
// load the host's KVM vendor module, which the module allows only when the
// guest CPU has usable VMX or SVM: libvirt's default qemu64 model hides them,
// so the check needs the host CPU passed through. /dev/kvm alone proves
// nothing, because the guest creates it as a static device node, and waiting
// for udev's autoload would race the check, so it loads the module itself.
// Other hosts cannot give a guest KVM, so the check does not apply to them.
func checkGuestNestedKVM(ctx context.Context, handle *VMHandle) error {
	module := hostNestedKVMModule()
	if handle.Plan.Accel != "kvm" || module == "" {
		return nil
	}
	client, err := DialAgent(ctx, handle.Plan.VSock.GuestCID, handle.Plan.VSock.Port, handle.Result.Artifacts.VSockTranscript)
	if err != nil {
		return err
	}
	defer client.Close()
	guest := NewGuestControl(handle.Result, client)
	_, err = guest.RunCommand(ctx, GuestCommandRequest{
		Name: "nested-kvm",
		Argv: []string{"modprobe", module},
	})
	if err == nil {
		return nil
	}

	// The kernel's KVM messages say why, such as missing VMX features.
	reason := err.Error()
	record, journalErr := guest.RunCommand(ctx, GuestCommandRequest{
		Name:         "nested-kvm-kernel-log",
		Argv:         []string{"journalctl", "-k", "-b", "--no-pager", "-o", "cat", "--grep", "kvm"},
		AllowFailure: true,
	})
	if journalErr == nil {
		if log, readErr := os.ReadFile(record.Stdout); readErr == nil && len(log) > 0 {
			reason += "; guest kernel: " + strings.Join(strings.Fields(string(log)), " ")
		}
	}
	return fmt.Errorf("guest cannot load %s on a host with nested KVM: %s", module, reason)
}

// hostNestedKVMModule names the host's KVM vendor module when it has nested
// KVM enabled, and is empty otherwise.
func hostNestedKVMModule() string {
	for _, module := range []string{"kvm_intel", "kvm_amd"} {
		value, err := os.ReadFile("/sys/module/" + module + "/parameters/nested")
		if err != nil {
			continue
		}
		if v := strings.TrimSpace(string(value)); v == "Y" || v == "1" {
			return module
		}
	}
	return ""
}

// checkGuestBootVerdictWithinBound checks that a guest stalled on a device or
// unit reaches its own verdict before the host's bound ends the agent wait.
func checkGuestBootVerdictWithinBound(ctx context.Context, handle *VMHandle) error {
	client, err := DialAgent(ctx, handle.Plan.VSock.GuestCID, handle.Plan.VSock.Port, handle.Result.Artifacts.VSockTranscript)
	if err != nil {
		return err
	}
	defer client.Close()
	properties := []string{"DefaultDeviceTimeoutUSec", "DefaultTimeoutStartUSec", "DefaultTimeoutStopUSec"}
	record, err := NewGuestControl(handle.Result, client).RunCommand(ctx, GuestCommandRequest{
		Name: "manager-timeouts",
		Argv: []string{"busctl", "get-property", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", properties[0], properties[1], properties[2]},
	})
	if err != nil {
		return err
	}
	output, err := os.ReadFile(record.Stdout)
	if err != nil {
		return err
	}

	// busctl prints one "t <microseconds>" line for each property.
	fields := strings.Fields(string(output))
	if len(fields) != 2*len(properties) {
		return fmt.Errorf("manager timeouts = %q, want %d values", output, len(properties))
	}
	var total time.Duration
	for i, property := range properties {
		microseconds, err := strconv.ParseUint(fields[2*i+1], 10, 64)
		if err != nil || fields[2*i] != "t" || microseconds >= uint64(agentBootBound/time.Microsecond) {
			return fmt.Errorf("%s = %q %q, want less than %s", property, fields[2*i], fields[2*i+1], agentBootBound)
		}
		total += time.Duration(microseconds) * time.Microsecond
	}
	if total >= agentBootBound {
		return fmt.Errorf("guest timeouts %q sum to %s, want less than %s", output, total, agentBootBound)
	}
	return nil
}
