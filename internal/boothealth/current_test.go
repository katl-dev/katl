package boothealth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
)

// waitUnits is systemctl's view of a boot whose health passed every check but
// the management link: the settle target is reached, boot health exited, and
// the success barrier is still queued behind the wait unit. The barrier has no
// job once its dependencies are cancelled.
func waitUnits(barrierJob, waitState, waitJob, volumesState string) string {
	return "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=inactive\nJob=\n\n" +
		"Id=katl-boot-complete.target\nLoadState=loaded\nActiveState=inactive\nJob=" + barrierJob + "\n\n" +
		"Id=katl-volumes-activate.service\nLoadState=loaded\nActiveState=" + volumesState + "\nJob=\n\n" +
		"Id=katl-boot-link-wait.service\nLoadState=loaded\nActiveState=" + waitState + "\nJob=" + waitJob + "\n"
}

// waitingRoot writes a first install of gen0 on boot "boot-1" with the given
// wait record, and the selection a competing promotion of gen1 left when
// promoted is set.
func waitingRoot(t *testing.T, wait generation.LinkWait, promoted bool) string {
	t.Helper()
	root := t.TempDir()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	write := func(path, content string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/cmdline", "root=PARTUUID=11111111-2222-3333-4444-555555555555 katl.generation=gen0\n")
	write("proc/sys/kernel/random/boot_id", "boot-1\n")
	spec := generation.GenerationSpec{
		APIVersion: generation.APIVersion, Kind: generation.SpecKind, GenerationID: "gen0", RuntimeVersion: "0.1.0",
		Root: generation.RootSelection{
			Slot: "root-a", PartitionUUID: "11111111-2222-3333-4444-555555555555", RuntimeVersion: "0.1.0",
			RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64),
		},
		Boot:      generation.BootSelection{UKIPath: "/efi/EFI/Linux/katl-gen0.efi", LoaderEntryPath: "loader/entries/katl-gen0.conf"},
		CreatedAt: now,
	}
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStatePending, generation.HealthStateUnknown, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
	selection := generation.BootSelectionRecord{
		APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind, UpdatedAt: now,
		DefaultGenerationID: "gen0", DefaultBootEntry: spec.Boot.LoaderEntryPath,
		TargetBootGenerationID: "gen0", TargetBootEntry: spec.Boot.LoaderEntryPath,
		BootedGenerationID: "gen0", BootedBootEntry: spec.Boot.LoaderEntryPath,
		Generation0FallbackID: "gen0", PendingHealthValidation: true, PersistentDefaultPromotion: generation.DefaultPromotionPending,
	}
	if promoted {
		selection.DefaultGenerationID, selection.DefaultBootEntry = "gen1", "loader/entries/katl-gen1.conf"
		selection.TargetBootGenerationID, selection.TargetBootEntry = "", ""
		selection.PendingHealthValidation, selection.PersistentDefaultPromotion = false, generation.DefaultPromotionDone
	}
	if err := generation.WriteBootSelection(root, selection); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(wait)
	if err != nil {
		t.Fatal(err)
	}
	write("run/katl/boot-health/link-wait", string(data))
	return root
}

func fakeSystemctl(units string, failed ...string) func(context.Context, []string) ([]byte, error) {
	return func(_ context.Context, argv []string) ([]byte, error) {
		switch {
		case slices.Contains(argv, "--property=Requires"):
			return []byte("systemd-networkd.service sshd.service\n"), nil
		case slices.Contains(argv, "--property=Id,ActiveState"):
			var out strings.Builder
			for _, unit := range []string{"systemd-networkd.service", "sshd.service"} {
				state := "active"
				if slices.Contains(failed, unit) {
					state = "failed"
				}
				out.WriteString("Id=" + unit + "\nActiveState=" + state + "\n\n")
			}
			return []byte(out.String()), nil
		}
		return []byte(units), nil
	}
}

// The wait is this boot's outcome only while boot health passed; a failure
// that systemd reports, or a record from another boot, reports as before.
func TestReadLinkWait(t *testing.T) {
	waiting := generation.LinkWait{
		BootID: "boot-1", GenerationID: "gen0", State: generation.LinkWaitWaiting, ConfirmOperationID: "health-boot-1",
		Reason: "systemd-networkd reports required link enp1s0 not online", Links: []string{"enp1s0"},
	}
	withdrawn := waiting
	withdrawn.State, withdrawn.WithdrawnBy = generation.LinkWaitWithdrawn, "bootstrap-1"
	stale := waiting
	stale.BootID = "boot-0"
	for _, tc := range []struct {
		name     string
		wait     generation.LinkWait
		promoted bool
		units    string
		failed   []string
		state    string
		contains []string
		guided   bool
	}{
		{name: "waiting", wait: waiting, units: waitUnits("2611", "activating", "", "active"), state: Pending, guided: true,
			contains: []string{"waiting for management link", "enp1s0", "Connect the link"}},
		{name: "wait start queued", wait: waiting, units: waitUnits("2611", "inactive", "2612", "active"), state: Pending, guided: true,
			contains: []string{"waiting for management link", "enp1s0", "Connect the link"}},
		{name: "withdrawn", wait: withdrawn, promoted: true, units: waitUnits("", "failed", "", "active"), state: Unhealthy, guided: true,
			contains: []string{"generation gen0 was not confirmed on this boot", "bootstrap-1", "Generation gen1 boots next", "katlctl node reboot"}},
		{name: "waiting with the wait unit dead", wait: waiting, units: waitUnits("", "failed", "", "active"), state: Failed, guided: true,
			contains: []string{"the management-link wait stopped", "journalctl -b -u katl-boot-link-wait", "katlctl node reboot"}},
		{name: "waiting with a failed required unit", wait: waiting, units: waitUnits("2611", "activating", "", "active"), failed: []string{"sshd.service"},
			state: Failed, contains: []string{"Required units failed: sshd.service"}},
		{name: "waiting with failed volumes", wait: waiting, units: waitUnits("2611", "activating", "", "failed"), state: Failed,
			contains: []string{"waiting for management link", "katl-volumes-activate.service failed in this boot"}},
		{name: "record from another boot", wait: stale, units: waitUnits("", "inactive", "", "active"), state: Failed,
			contains: []string{"katl-boot-health.service did not run in this boot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := waitingRoot(t, tc.wait, tc.promoted)
			health := Reader{Root: root, RunCommand: fakeSystemctl(tc.units, tc.failed...)}.Read(t.Context())
			if health.State != tc.state || health.Guided != tc.guided {
				t.Fatalf("Read() = %s guided %v (%s), want %s guided %v", health.State, health.Guided, health.Diagnostic, tc.state, tc.guided)
			}
			for _, want := range tc.contains {
				if !strings.Contains(health.Diagnostic, want) {
					t.Errorf("diagnostic %q lacks %q", health.Diagnostic, want)
				}
			}
		})
	}
}

// Between the settle target and the success barrier, boot health has exited
// and the barrier's queued job waits on the link-wait unit before the unit
// has written its record. Boot health is then unfinished, not skipped.
func TestReadWaitQueuedWithoutRecord(t *testing.T) {
	stale := generation.LinkWait{BootID: "boot-0", GenerationID: "gen0", State: generation.LinkWaitWaiting, ConfirmOperationID: "health-boot-0"}
	for _, tc := range []struct {
		name     string
		units    string
		failed   []string
		state    string
		contains string
	}{
		{name: "wait start queued", units: waitUnits("2611", "inactive", "2612", "active"), state: Pending,
			contains: "katl-boot-health.service has not finished for this boot"},
		{name: "wait starting", units: waitUnits("2611", "activating", "", "active"), state: Pending,
			contains: "katl-boot-health.service has not finished for this boot"},
		{name: "wait exited, barrier queued", units: waitUnits("2611", "inactive", "", "active"), state: Pending,
			contains: "katl-boot-health.service has not finished for this boot"},
		{name: "wait queued behind a failed required unit", units: waitUnits("2611", "inactive", "2612", "active"), failed: []string{"sshd.service"}, state: Failed,
			contains: "katl-boot-health.service did not run in this boot. Required units failed: sshd.service"},
		{name: "no wait queued", units: waitUnits("", "inactive", "", "active"), state: Failed,
			contains: "katl-boot-health.service did not run in this boot"},
	} {
		for _, record := range []string{"absent", "another boot"} {
			t.Run(tc.name+", record "+record, func(t *testing.T) {
				root := waitingRoot(t, stale, false)
				if record == "absent" {
					if err := os.Remove(filepath.Join(root, "run/katl/boot-health/link-wait")); err != nil {
						t.Fatal(err)
					}
				}

				health := Reader{Root: root, RunCommand: fakeSystemctl(tc.units, tc.failed...)}.Read(t.Context())

				if health.State != tc.state {
					t.Fatalf("Read() = %s (%s), want %s", health.State, health.Diagnostic, tc.state)
				}
				if !strings.Contains(health.Diagnostic, tc.contains) {
					t.Errorf("diagnostic %q lacks %q", health.Diagnostic, tc.contains)
				}
			})
		}
	}
}

// A first boot whose configuration names an interface the node does not have
// cannot take the apply that other boot health failures suggest.
func TestReadAbsentLink(t *testing.T) {
	const repair = "katlctl install apply --config cluster.yaml --node <node>"
	const absent = "10-lan.network names interface enp9s0, which this node does not have"
	failedUnits := "Id=katl-boot-health-settled.target\nLoadState=loaded\nActiveState=active\nJob=\n\n" +
		"Id=katl-boot-health.service\nLoadState=loaded\nActiveState=failed\nJob=\n"
	waiting := generation.LinkWait{
		BootID: "boot-1", GenerationID: "gen0", State: generation.LinkWaitWaiting, ConfirmOperationID: "health-boot-1",
		Reason: "systemd-networkd reports required link bond0 not online", Links: []string{"bond0"}, Absent: absent,
	}
	for _, tc := range []struct {
		name      string
		unitName  string
		promoted  bool
		units     string
		state     string
		reinstall bool
	}{
		{name: "failed first boot", unitName: "enp9s0", units: failedUnits, state: Failed, reinstall: true},
		{name: "failed first boot, interface present", unitName: "enp1s0", units: failedUnits, state: Failed},
		{name: "failed boot of a node that can apply", unitName: "enp9s0", promoted: true, units: failedUnits, state: Failed},
		{name: "waiting first boot", unitName: "enp9s0", units: waitUnits("2611", "activating", "", "active"), state: Pending, reinstall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := waitingRoot(t, waiting, tc.promoted)
			if tc.units == failedUnits {
				if err := os.Remove(filepath.Join(root, "run/katl/boot-health/link-wait")); err != nil {
					t.Fatal(err)
				}
			}
			unit := filepath.Join(root, "etc/systemd/network/10-lan.network")
			if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unit, []byte("[Match]\nName="+tc.unitName+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			reader := Reader{Root: root, RunCommand: fakeSystemctl(tc.units), ReadNetwork: func(context.Context) ([]byte, error) {
				return []byte(`{"Interfaces":[{"Name":"lo"},{"Name":"enp1s0"}]}`), nil
			}}

			health := reader.Read(t.Context())

			if health.State != tc.state {
				t.Fatalf("Read() = %s (%s), want %s", health.State, health.Diagnostic, tc.state)
			}
			if got := strings.Contains(health.Diagnostic, repair); got != tc.reinstall {
				t.Errorf("diagnostic %q names reinstall = %t, want %t", health.Diagnostic, got, tc.reinstall)
			}
			if tc.reinstall && !strings.Contains(health.Diagnostic, absent) {
				t.Errorf("diagnostic %q lacks %q", health.Diagnostic, absent)
			}
		})
	}
}

// One link's next step and the activation failure fit before the diagnostic
// reaches the link's error, whose length is unbounded.
func TestReadPlacesLinkRecovery(t *testing.T) {
	const (
		reconfigured = `{"outcome":"reconfigured"}`
		failed       = `{"outcome":"failed","error":"access denied"}`
	)
	units := waitUnits("", "inactive", "", "active") +
		"\nId=katl-generation-activate.service\nLoadState=loaded\nActiveState=failed\nJob=\n"
	for _, tc := range []struct {
		name    string
		records map[string]string
		leads   []string
		follows []string
	}{
		{name: "failed", records: map[string]string{"enp1s0": failed},
			leads:   []string{"Required link enp1s0 could not be reconfigured", "run 'systemctl reboot'"},
			follows: []string{"access denied", "'katlctl node reboot <node>' works only while another management link reaches the node"}},
		{name: "result not recorded", records: map[string]string{"enp1s0": ""},
			leads:   []string{"Required link enp1s0 reconfiguration result was not recorded", "run 'systemctl reboot'"},
			follows: []string{"Link enp1s0 recovery was attempted once in this boot"}},
		{name: "reconfigured", records: map[string]string{"enp1s0": reconfigured},
			follows: []string{"Required link enp1s0 was reconfigured"}},
		// Records are read in link order, here the reverse of the order wanted.
		{name: "mixed", records: map[string]string{"enp1s0": reconfigured, "enp2s0": failed, "enp3s0": ""},
			leads:   []string{"Required link enp2s0 could not be reconfigured"},
			follows: []string{"access denied", "Required link enp3s0 reconfiguration result was not recorded", "Required link enp1s0 was reconfigured"}},
		{name: "unreadable", records: map[string]string{"enp1s0": "{"},
			follows: []string{"Cannot read link recovery records"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := waitingRoot(t, generation.LinkWait{BootID: "boot-0"}, false)
			reader := Reader{Root: root, RunCommand: fakeSystemctl(units)}
			rest := reader.Read(t.Context()).Diagnostic
			dir := filepath.Join(root, "run/katl/link-recovery")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for link, record := range tc.records {
				if err := os.WriteFile(filepath.Join(dir, link), []byte(record), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			diagnostic := reader.Read(t.Context()).Diagnostic

			before, after, found := strings.Cut(diagnostic, rest)
			if rest == "" || !found {
				t.Fatalf("diagnostic %q lacks the text it had without records, %q", diagnostic, rest)
			}
			for _, want := range tc.leads {
				if !strings.Contains(before, want) {
					t.Errorf("diagnostic %q does not start with %q", diagnostic, want)
				}
			}
			for _, want := range tc.follows {
				if !strings.Contains(after, want) {
					t.Errorf("diagnostic %q does not end with %q", diagnostic, want)
				}
			}
		})
	}
}
