package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/managementnetwork"
)

const (
	offlineLink = `{"Interfaces":[{"Name":"enp1s0","NetworkFile":"10-lan.network","RequiredForOnline":true,"OnlineState":"offline","OperationalState":"no-carrier","CarrierState":"no-carrier","AddressState":"off"}]}`
	onlineLink  = `{"Interfaces":[{"Name":"enp1s0","NetworkFile":"10-lan.network","RequiredForOnline":true,"OnlineState":"online","OperationalState":"routable","CarrierState":"carrier","AddressState":"routable"}]}`
	unroutable  = `{"Interfaces":[{"Name":"enp1s0","NetworkFile":"10-lan.network","RequiredForOnline":true,"OnlineState":"online","OperationalState":"degraded","CarrierState":"carrier","AddressState":"degraded"}]}`
	noRequired  = `{"Interfaces":[{"Name":"enp1s0","NetworkFile":"10-lan.network","RequiredForOnline":false,"OnlineState":"offline"}]}`
)

var errNetworkctl = errors.New("networkctl list: exit status 1")

// readsInOrder answers each networkctl read with the next state, repeating
// the last one.
func readsInOrder(t *testing.T, states ...string) {
	t.Helper()
	old := readNetworkctlState
	t.Cleanup(func() { readNetworkctlState = old })
	calls := 0
	readNetworkctlState = func(context.Context) ([]byte, error) {
		state := states[min(calls, len(states)-1)]
		calls++
		if state == "error" {
			return nil, errNetworkctl
		}
		return []byte(state), nil
	}
}

// The deadline's verdict rests on the last completed attempt before it
// expired: only offline required links begin a wait.
func TestExpiryObservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		states   []string
		waitable bool
		links    []string
	}{
		{name: "offline then read error", states: []string{offlineLink, "error"}},
		{name: "no required link", states: []string{noRequired}},
		{name: "no routable required link", states: []string{unroutable}, waitable: true, links: []string{"enp1s0"}},
		{name: "offline", states: []string{"error", offlineLink}, waitable: true, links: []string{"enp1s0"}},
		{name: "ready", states: []string{offlineLink, onlineLink}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				isolateLinkRecoveryRecords(t)
				readsInOrder(t, tc.states...)
				ctx, stop := context.WithTimeout(t.Context(), 4*time.Second)
				defer stop()

				err := awaitManagementNetwork(ctx)
				if tc.name == "ready" {
					if err != nil {
						t.Fatalf("awaitManagementNetwork() = %v, want ready", err)
					}
					return
				}
				var expiry *managementExpiry
				if !errors.As(err, &expiry) || expiry.waitable() != tc.waitable {
					t.Fatalf("awaitManagementNetwork() = %v, want an expiry with waitable %v", err, tc.waitable)
				}
				if tc.waitable && !reflect.DeepEqual(expiry.observation.OfflineLinks, tc.links) {
					t.Fatalf("offline links = %v, want %v", expiry.observation.OfflineLinks, tc.links)
				}
			})
		})
	}
}

// countingOwner counts the confirms the command asks the owner for.
type countingOwner struct {
	bootOwner
	confirms int
}

func (o *countingOwner) ConfirmBoot(reason string) (generation.BootHealthResult, error) {
	o.confirms++
	return o.bootOwner.ConfirmBoot(reason)
}

// waitingNode is a first install of gen0 whose management link is missing.
// The real owner runs with in-memory firmware; it returns the root and the
// counting owner every command invocation uses.
func waitingNode(t *testing.T, knownGood bool) (string, string, *countingOwner) {
	t.Helper()
	root := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	writeCommandGeneration(t, root, "gen0", now.Add(-time.Hour))
	if knownGood {
		markCommandGenerationHealthy(t, root, "gen0", now.Add(-time.Minute))
	}
	entry := "loader/entries/katl-gen0.conf"
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{
		APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind, UpdatedAt: now,
		DefaultGenerationID: "gen0", DefaultBootEntry: entry, TargetBootGenerationID: "gen0", TargetBootEntry: entry,
		BootedGenerationID: "gen0", BootedBootEntry: entry, Generation0FallbackID: "gen0",
		PendingHealthValidation: !knownGood, PersistentDefaultPromotion: generation.DefaultPromotionPending,
	}); err != nil {
		t.Fatal(err)
	}
	bootID := filepath.Join(root, "proc/sys/kernel/random/boot_id")
	if err := os.MkdirAll(filepath.Dir(bootID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bootID, []byte("boot-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdline := writeCommandLine(t, root, "root=PARTUUID=11111111-2222-3333-4444-555555555555 katl.generation=gen0")
	oldClock := bootHealthClock
	bootHealthClock = func() time.Time { return now }
	t.Cleanup(func() { bootHealthClock = oldClock })
	useTestOwner(t, "katl-gen0.conf")
	real := newBootOwner
	owner := &countingOwner{}
	newBootOwner = func(root, commandLine string) (bootOwner, error) {
		inner, err := real(root, commandLine)
		owner.bootOwner = inner
		return owner, err
	}
	return root, cmdline, owner
}

func expireOffline(t *testing.T) {
	t.Helper()
	old := waitForManagementNetwork
	waitForManagementNetwork = func(context.Context) error {
		return &managementExpiry{reason: "required link enp1s0 not online", observation: &managementnetwork.Observation{
			Reason: "systemd-networkd reports required link enp1s0 not online", OfflineLinks: []string{"enp1s0"},
			PresentNames: []string{"lo", "enp1s0"},
		}}
	}
	t.Cleanup(func() { waitForManagementNetwork = old })
}

func readWaitRecord(t *testing.T, root string) (generation.LinkWait, []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "run/katl/boot-health/link-wait"))
	if err != nil {
		t.Fatal(err)
	}
	var wait generation.LinkWait
	if err := json.Unmarshal(data, &wait); err != nil {
		t.Fatal(err)
	}
	return wait, data
}

// Without a trial, a missing link at expiry begins a wait and exits
// successfully, so katl-boot-recovery.service never runs and nothing durable
// changes.
func TestRunWaitsWithoutTrial(t *testing.T) {
	root, cmdline, owner := waitingNode(t, false)
	expireOffline(t)
	selection := filepath.Join(root, "var/lib/katl/boot/selection.json")
	before, err := os.ReadFile(selection)
	if err != nil {
		t.Fatal(err)
	}
	_, statusBefore, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := run(t.Context(), []string{"--root", root, "--cmdline", cmdline}, &stdout); err != nil {
		t.Fatalf("run() error = %v, want a successful exit that begins the wait", err)
	}
	if !strings.Contains(stdout.String(), "result=waiting") || !strings.Contains(stdout.String(), "Connect the link or check the switch port") {
		t.Fatalf("stdout = %q, want the waiting line", stdout.String())
	}
	if wait, _ := readWaitRecord(t, root); wait.State != generation.LinkWaitWaiting || owner.confirms != 0 {
		t.Fatalf("wait %s after %d confirms, want waiting and none", wait.State, owner.confirms)
	}
	if after, err := os.ReadFile(selection); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("beginning the wait changed the selection: %s", after)
	}
	if _, statusAfter, err := generation.ReadGeneration(root, "gen0"); err != nil || !reflect.DeepEqual(statusAfter, statusBefore) {
		t.Fatalf("beginning the wait changed gen0 status: %+v", statusAfter)
	}
}

// A wait on a bond whose port name matches no interface says so and gives the
// repair, because connecting a link cannot end it.
func TestRunWaitNamesAbsentLink(t *testing.T) {
	root, cmdline, _ := waitingNode(t, false)
	unit := filepath.Join(root, "etc/systemd/network/10-port.network")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Match]\nName=enp9s0\n[Network]\nBond=bond0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	expireOffline(t)

	var stdout bytes.Buffer
	if err := run(t.Context(), []string{"--root", root, "--cmdline", cmdline}, &stdout); err != nil {
		t.Fatalf("run() error = %v, want a wait", err)
	}

	for _, want := range []string{"10-port.network names interface enp9s0, which this node does not have", "katlctl install apply"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout = %q, want %q", stdout.String(), want)
		}
	}
}

func TestRunLeavesWaitToLinkService(t *testing.T) {
	for _, name := range []string{"link down", "link up"} {
		t.Run(name, func(t *testing.T) {
			root, cmdline, owner := waitingNode(t, false)
			expireOffline(t)
			args := []string{"--root", root, "--cmdline", cmdline}
			if err := run(t.Context(), args, nil); err != nil {
				t.Fatal(err)
			}
			_, beforeWait := readWaitRecord(t, root)
			beforeSelection, err := generation.ReadBootSelection(root)
			if err != nil {
				t.Fatal(err)
			}

			if name == "link up" {
				stubManagementNetwork(t)
			}
			var stdout bytes.Buffer
			if err := run(t.Context(), args, &stdout); err != nil {
				t.Errorf("rerunning boot health: %v", err)
			}

			if !strings.Contains(stdout.String(), "result=waiting") || !strings.Contains(stdout.String(), "enp1s0") {
				t.Errorf("stdout = %q, want the waiting line naming enp1s0", stdout.String())
			}
			if owner.confirms != 0 {
				t.Errorf("owner confirmed %d times, want none", owner.confirms)
			}
			if _, after := readWaitRecord(t, root); !bytes.Equal(after, beforeWait) {
				t.Errorf("rerunning boot health changed the wait: %s", after)
			}
			if after, err := generation.ReadBootSelection(root); err != nil || !reflect.DeepEqual(after, beforeSelection) {
				t.Errorf("rerunning boot health changed the selection: %+v, %v", after, err)
			}
		})
	}
}

func TestRunReportsSupersededConfirm(t *testing.T) {
	root, cmdline, _ := waitingNode(t, false)
	now := bootHealthClock()
	status, err := generation.NewConfigApplyStatus(generation.ConfigApplyStatusRequest{
		GenerationID: "gen0", PreviousGeneration: "earlier", RequestedApplyMode: generation.ApplyModeAuto,
		AcceptedApplyMode: generation.ApplyModeNextBoot, ChangedDomains: []string{"host-configuration"},
		HealthState: generation.HealthStateUnknown, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, err = generation.MarkConfigApplyPhase(status, generation.ConfigApplyPhaseNextBoot, now)
	if err != nil {
		t.Fatal(err)
	}
	path, err := generation.ConfigApplyStatusPath(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteConfigApplyStatus(path, status); err != nil {
		t.Fatal(err)
	}

	// Another run can record a wait after this run reads the initial state.
	oldWait := waitForManagementNetwork
	t.Cleanup(func() { waitForManagementNetwork = oldWait })
	waitForManagementNetwork = func(context.Context) error {
		mover, err := newBootOwner(root, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, began, err := mover.BeginLinkWait("required link is offline", []string{"enp1s0"}, ""); err != nil || !began {
			t.Fatalf("BeginLinkWait() = %t, %v, want a wait", began, err)
		}
		if _, err := mover.EndLinkWait("the retry deadline failed"); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	var stdout bytes.Buffer
	err = run(t.Context(), []string{"--root", root, "--cmdline", cmdline}, &stdout)
	if err == nil || !strings.Contains(stdout.String(), "the retry deadline failed") || strings.Contains(stdout.String(), "result=success") {
		t.Errorf("run() = %v, stdout %q, want the withdrawn wait without success", err, stdout.String())
	}
	if after, err := generation.ReadConfigApplyStatus(path); err != nil || after.Phase != generation.ConfigApplyPhaseNextBoot {
		t.Errorf("config apply status = %+v, %v, want next-boot", after, err)
	}
}

// A boot the owner does not let wait, such as a trial, fails as before so
// recovery can resolve it.
func TestRunFailsTrialWithoutLink(t *testing.T) {
	root := t.TempDir()
	writeCommandGeneration(t, root, "gen1", time.Now().Add(-time.Hour))
	cmdline := writeCommandLine(t, root, "root=PARTUUID=11111111-2222-3333-4444-555555555555 katl.generation=gen1")
	oldOwner := newBootOwner
	newBootOwner = func(string, string) (bootOwner, error) { return fixedOwner{}, nil }
	t.Cleanup(func() { newBootOwner = oldOwner })
	expireOffline(t)

	var stdout bytes.Buffer
	err := run(t.Context(), []string{"--root", root, "--cmdline", cmdline}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "management network unavailable") || !strings.Contains(stdout.String(), "result=failure") {
		t.Fatalf("run() = %v, stdout %q, want the failure that starts recovery", err, stdout.String())
	}
}

// A wait that ended decides the boot for every later health run: nothing
// asks the owner to confirm, even for a known-good generation.
func TestRunSkipsConfirmOnTerminalRecord(t *testing.T) {
	for _, tc := range []struct {
		state generation.LinkWaitState
		fails bool
	}{
		{state: generation.LinkWaitWithdrawn, fails: true},
		{state: generation.LinkWaitConfirmed},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			root, cmdline, owner := waitingNode(t, true)
			stubManagementNetwork(t)
			data, err := json.Marshal(generation.LinkWait{
				BootID: "boot-1", GenerationID: "gen0", State: tc.state, WithdrawnBy: "apply-8", ConfirmOperationID: "health-boot-1",
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "run/katl/boot-health/link-wait")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}

			for _, args := range [][]string{{}, {"--await-link"}} {
				var stdout bytes.Buffer
				err := run(t.Context(), append([]string{"--root", root, "--cmdline", cmdline}, args...), &stdout)
				if (err != nil) != tc.fails {
					t.Fatalf("run(%v) error = %v, want failure %v", args, err, tc.fails)
				}
				if tc.state == generation.LinkWaitWithdrawn &&
					(!strings.Contains(stdout.String(), "result=superseded") || !strings.Contains(stdout.String(), "apply-8") || strings.Contains(stdout.String(), "result=success")) {
					t.Errorf("run(%v) stdout = %q, want the superseded result naming apply-8", args, stdout.String())
				}
			}
			if owner.confirms != 0 {
				t.Fatalf("a final wait asked the owner for %d confirms", owner.confirms)
			}
		})
	}
}

// Each retry is one observation and one deadline. A read error leaves the
// wait as it was, a ready link confirms once, and a deadline that fails ends
// the wait with a failed unit.
func TestAwaitLinkAttempts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		states    []string
		retries   []error
		fails     bool
		state     generation.LinkWaitState
		confirms  int
		unchanged bool
	}{
		{name: "read error", states: []string{"error"}, retries: []error{nil, errors.New("marker lost")},
			fails: true, state: generation.LinkWaitWithdrawn, unchanged: true},
		{name: "ready", states: []string{offlineLink, "error", onlineLink}, retries: []error{nil, nil},
			state: generation.LinkWaitConfirmed, confirms: 1},
		{name: "retry deadline cannot be armed", states: []string{offlineLink}, retries: []error{errors.New("systemctl start: access denied")},
			fails: true, state: generation.LinkWaitWithdrawn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, cmdline, owner := waitingNode(t, false)
			expireOffline(t)
			if err := run(t.Context(), []string{"--root", root, "--cmdline", cmdline}, nil); err != nil {
				t.Fatal(err)
			}
			_, began := readWaitRecord(t, root)
			readsInOrder(t, tc.states...)
			var changed []string
			old := waitForRetry
			retries := 0
			waitForRetry = func(context.Context) error {
				if _, data := readWaitRecord(t, root); !bytes.Equal(data, began) {
					changed = append(changed, string(data))
				}
				err := tc.retries[min(retries, len(tc.retries)-1)]
				retries++
				return err
			}
			t.Cleanup(func() { waitForRetry = old })

			var stdout bytes.Buffer
			err := run(t.Context(), []string{"--root", root, "--cmdline", cmdline, "--await-link"}, &stdout)
			if (err != nil) != tc.fails {
				t.Fatalf("--await-link error = %v, want failure %v; stdout %q", err, tc.fails, stdout.String())
			}
			if wait, _ := readWaitRecord(t, root); wait.State != tc.state {
				t.Fatalf("wait is %s, want %s", wait.State, tc.state)
			}
			if owner.confirms != tc.confirms {
				t.Fatalf("owner confirmed %d times, want %d", owner.confirms, tc.confirms)
			}
			if tc.unchanged && len(changed) > 0 {
				t.Fatalf("a read error rewrote the wait: %s", changed)
			}
			if tc.state == generation.LinkWaitConfirmed && !strings.Contains(stdout.String(), "result=success") {
				t.Fatalf("stdout = %q, want the success line", stdout.String())
			}
		})
	}
}
