package generation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/workstationtest"
)

// menuOrder lists the generations of the entries on the ESP at esp in the
// order systemd ranks them. bootctl sorts them as systemd-boot does, which
// makes it the judge of what a node's menu and fallback do.
func menuOrder(t *testing.T, esp string) []string {
	t.Helper()
	command := exec.Command(workstationtest.Tool(t, "bootctl"), "--esp-path="+esp, "--boot-path="+esp, "--json=short", "list")
	command.Env = append(os.Environ(), "SYSTEMD_RELAX_ESP_CHECKS=1", "SYSTEMD_RELAX_XBOOTLDR_CHECKS=1")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("bootctl list: %v", err)
	}
	var entries []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(output, &entries); err != nil {
		t.Fatalf("decode bootctl list %q: %v", output, err)
	}
	var order []string
	for _, entry := range entries {
		// The host's firmware may report loaders of its own.
		if entry.Type != "type1" {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(entry.ID, "katl-"), ".conf")
		if !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	return order
}

type orderedGeneration struct {
	id, version string
	// unordered marks an entry written by a release that does not order them.
	unordered bool
}

// writeOrderWorld writes each generation's record and entry, oldest first.
func writeOrderWorld(t *testing.T, root string, generations []orderedGeneration) {
	t.Helper()
	start := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	for i, g := range generations {
		record := abRecord(t, g.id, "root-a", "11111111-2222-3333-4444-555555555555", g.version, "v1.36.1", start.Add(time.Duration(i)*time.Minute))
		record.Boot.LoaderEntryPath = "loader/entries/katl-" + g.id + ".conf"
		status, err := NewGenerationStatus(SpecFromRecord(record), CommitStateCommitted, BootStateGood, HealthStateHealthy, record.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteGeneration(root, SpecFromRecord(record), status, ExtensionRecords{}); err != nil {
			t.Fatal(err)
		}
		request := LoaderRequest{Record: record, MachineID: testMachineID}
		esp := filepath.Join(root, "efi")
		if g.unordered {
			err = StagePrebootEntry(esp, request)
		} else {
			_, err = WriteEntry(esp, request)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Version strings and generation IDs both disagree with the order in which the
// generations were made, so neither can be what ranks them.
func TestBootEntryOrder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		generations []orderedGeneration
		// healthy is a boot of a release that orders entries, passing health.
		healthy bool
		want    []string
	}{
		{
			name: "final after its candidate",
			generations: []orderedGeneration{
				{id: "c", version: "2026.12.1-rc.1"},
				{id: "b", version: "2026.12.1"},
				{id: "a", version: "2026.12.1"},
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "older release installed after a newer one",
			generations: []orderedGeneration{
				{id: "b", version: "2026.12.2"},
				{id: "a", version: "2026.12.1"},
			},
			want: []string{"a", "b"},
		},
		{
			name: "upgrade from releases without a boot order",
			generations: []orderedGeneration{
				{id: "c", version: "2026.12.1-rc.1", unordered: true},
				{id: "b", version: "2026.12.1", unordered: true},
				{id: "a", version: "2026.12.2", unordered: true},
			},
			healthy: true,
			want:    []string{"a", "b", "c"},
		},
		{
			name: "rollback to a release without a boot order",
			generations: []orderedGeneration{
				{id: "c", version: "2026.12.1"},
				{id: "b", version: "2026.12.2"},
				{id: "a", version: "2026.12.1", unordered: true},
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "upgrade again after a rollback",
			generations: []orderedGeneration{
				{id: "d", version: "2026.12.2"},
				{id: "c", version: "2026.12.1", unordered: true},
				{id: "b", version: "2026.12.1-rc.1", unordered: true},
				{id: "a", version: "2026.12.3"},
			},
			healthy: true,
			want:    []string{"a", "b", "c", "d"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeOrderWorld(t, root, tc.generations)
			if tc.healthy {
				if err := orderEntries(root); err != nil {
					t.Fatalf("orderEntries() error = %v", err)
				}
			}

			if got := menuOrder(t, filepath.Join(root, "efi")); !slices.Equal(got, tc.want) {
				t.Fatalf("boot menu order = %v, want %v", got, tc.want)
			}
		})
	}
}

// A release before boot order was explicit stages its entry in this form and
// refuses, or is refused, when the two releases of an upgrade render it
// differently.
func TestMatchPrebootEntryFromEarlierRelease(t *testing.T) {
	record := abRecord(t, "gen2", "root-b", "66666666-7777-8888-9999-000000000000", "2026.12.2", "v1.36.1", time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC))
	record.Boot.UKIPath = "/efi/EFI/katl/katl-root-b-1.efi"
	root := t.TempDir()
	writeBootFixture(t, filepath.Join(root, "loader/entries/katl-gen2.conf"), []byte(`title KatlOS 2026.12.2 (Dec 30 09:00:00)
version 2026.12.2
sort-key katl
machine-id 0123456789abcdef0123456789abcdef
efi /EFI/katl/katl-root-b-1.efi
options root=PARTUUID=66666666-7777-8888-9999-000000000000 rootfstype=squashfs ro systemd.gpt_auto=no systemd.machine_id=0123456789abcdef0123456789abcdef katl.generation=gen2 katl.root-slot=root-b
`))

	matched, err := MatchPrebootEntry(root, LoaderRequest{Record: record, MachineID: testMachineID})
	if err != nil || !matched {
		t.Fatalf("MatchPrebootEntry() = %t, %v, want the staged entry accepted", matched, err)
	}
}
