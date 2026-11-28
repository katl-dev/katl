package recoverynetwork

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/networkdconfig"
)

const testGeneration = "2026.11.28-001"

var testCmdline = "root=PARTUUID=abc katl.generation=" + testGeneration + "\n"

type confextFiles map[string]string

// writeGeneration records a generation whose generated confexts hold the given
// files, each keyed by its path below the confext root.
func writeGeneration(t *testing.T, root string, confexts ...confextFiles) {
	t.Helper()
	record := generation.Record{
		APIVersion:   generation.APIVersion,
		Kind:         generation.Kind,
		GenerationID: testGeneration,
		Root:         generation.RootSelection{RuntimeInterface: "katl-runtime-1", Architecture: "x86_64"},
	}
	names := []string{"katl-node", "katl-extra"}
	for i, files := range confexts {
		rel := filepath.ToSlash(filepath.Join(generation.GenerationRecordsDir, testGeneration, "confext", names[i]))
		dir := filepath.Join(root, filepath.FromSlash(rel))
		for name, content := range files {
			path := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		digest, err := generation.DigestDirectory(dir)
		if err != nil {
			t.Fatal(err)
		}
		record.Confexts = append(record.Confexts, generation.GeneratedConfext{
			Name:           names[i],
			Path:           rel,
			ActivationPath: "/run/confexts/" + names[i],
			SHA256:         digest,
			Compatibility:  generation.ConfextCompatibility{ID: "katl", VersionID: "0.1.0", ConfextLevel: 1},
		})
	}
	path, err := generation.MetadataPath(root, testGeneration)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteRecord(path, record); err != nil {
		t.Fatal(err)
	}
}

func confextDir(root, name string) string {
	return filepath.Join(root, "var/lib/katl/generations", testGeneration, "confext", name)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func listTree(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != dir {
			rel, _ := filepath.Rel(dir, p)
			got = append(got, rel)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return got
}

func TestApplyCopiesVerifiedGenerationConfig(t *testing.T) {
	root := t.TempDir()
	const network = "[Match]\nName=en*\n\n[Network]\nAddress=192.0.2.10/24\nGateway=192.0.2.1\n"
	const dropIn = "[Network]\nDNS=192.0.2.53\n"
	const netdev = "[NetDev]\nName=bond0\nKind=bond\n"
	writeGeneration(t, root, confextFiles{
		"etc/systemd/network/20-uplink.network":               network,
		"etc/systemd/network/20-uplink.network.d/50-dns.conf": dropIn,
		"etc/systemd/network/30-bond0.netdev":                 netdev,
		"etc/hostname":                                        "cp-1\n",
	})
	if err := os.Symlink("/dev/null", filepath.Join(confextDir(root, "katl-node"), "etc/systemd/network/99-mask.link")); err != nil {
		t.Fatal(err)
	}
	// The symlink is part of the confext, so the recorded digest must cover it.
	writeGenerationDigest(t, root)

	state, err := Apply(root, testCmdline)
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	if state.Source != "generation" || state.GenerationID != testGeneration || state.Reason != "" {
		t.Fatalf("state = %+v", state)
	}
	dir := filepath.Join(root, "run/systemd/network")
	for name, want := range map[string]string{
		"20-uplink.network":               network,
		"20-uplink.network.d/50-dns.conf": dropIn,
		"30-bond0.netdev":                 netdev,
	} {
		if got := readFile(t, filepath.Join(dir, name)); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("%s mode = %v (%v), want 0644", name, info.Mode(), err)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "99-mask.link")); err != nil || target != "/dev/null" {
		t.Errorf("99-mask.link target = %q (%v), want /dev/null", target, err)
	}
	info, err := os.Stat(filepath.Join(dir, "20-uplink.network.d"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("drop-in directory mode = %v (%v), want 0755", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "10-lan.network")); !os.IsNotExist(err) {
		t.Errorf("default file written beside generation files: %v", err)
	}
	// Only networkd files are copied, nothing else from the confext.
	if got := listTree(t, filepath.Join(root, "run")); strings.Contains(strings.Join(got, "\n"), "hostname") {
		t.Errorf("run tree = %v", got)
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, "run/katl/recovery-network/state.json"))), &raw); err != nil {
		t.Fatal(err)
	}
	files, _ := raw["files"].([]any)
	if raw["source"] != "generation" || raw["generationID"] != testGeneration || len(files) != 4 {
		t.Errorf("state.json = %v", raw)
	}
	read, ok, err := Read(root)
	if err != nil || !ok || read.Source != "generation" || len(read.Files) != 4 {
		t.Errorf("Read() = %+v, %v, %v", read, ok, err)
	}
}

// writeGenerationDigest re-records the digest of each confext after a fixture
// changed its contents.
func writeGenerationDigest(t *testing.T, root string) {
	t.Helper()
	path, err := generation.MetadataPath(root, testGeneration)
	if err != nil {
		t.Fatal(err)
	}
	record, err := generation.ReadRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range record.Confexts {
		digest, err := generation.DigestDirectory(filepath.Join(root, strings.TrimPrefix(record.Confexts[i].Path, "/")))
		if err != nil {
			t.Fatal(err)
		}
		record.Confexts[i].SHA256 = digest
	}
	if err := generation.WriteRecord(path, record); err != nil {
		t.Fatal(err)
	}
}

func TestApplyFallsBackToDefault(t *testing.T) {
	const unit = "etc/systemd/network/20-uplink.network"
	const network = "[Match]\nName=en*\n"
	tests := []struct {
		name    string
		prepare func(t *testing.T, root string) string
		reason  string
	}{
		{
			name: "digest mismatch",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{unit: network})
				f, err := os.OpenFile(filepath.Join(confextDir(root, "katl-node"), unit), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if _, err := f.WriteString("# tampered\n"); err != nil {
					t.Fatal(err)
				}
				return testCmdline
			},
			reason: "SHA-256 mismatch",
		},
		{
			name: "unreadable record",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{unit: network})
				path, _ := generation.MetadataPath(root, testGeneration)
				if err := os.WriteFile(path, []byte(`{"truncated":`), 0o644); err != nil {
					t.Fatal(err)
				}
				return testCmdline
			},
		},
		{
			name: "missing generation record",
			prepare: func(t *testing.T, root string) string {
				return testCmdline
			},
		},
		{
			name: "no generation on the command line",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{unit: network})
				return "root=PARTUUID=abc\n"
			},
			reason: "katl.generation",
		},
		{
			name: "missing network directory",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{"etc/hostname": "cp-1\n"})
				return testCmdline
			},
		},
		{
			name: "no network unit",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{"etc/systemd/network/30-bond0.netdev": "[NetDev]\nName=bond0\nKind=bond\n"})
				return testCmdline
			},
			reason: ".network",
		},
		{
			name: "invalid networkd path",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{unit: network, "etc/systemd/network/notes.txt": "x"})
				return testCmdline
			},
			reason: "notes.txt",
		},
		{
			name: "path supplied by two confexts",
			prepare: func(t *testing.T, root string) string {
				writeGeneration(t, root, confextFiles{unit: network}, confextFiles{unit: "[Match]\nName=eth*\n"})
				return testCmdline
			},
			reason: "20-uplink.network",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			cmdline := test.prepare(t, root)

			state, err := Apply(root, cmdline)
			if err != nil {
				t.Fatalf("Apply() error = %v", err)
			}

			if state.Source != "default" || state.Reason == "" || !strings.Contains(state.Reason, test.reason) {
				t.Fatalf("state = %+v, want default with reason containing %q", state, test.reason)
			}
			dir := filepath.Join(root, "run/systemd/network")
			if got := listTree(t, dir); len(got) != 1 || got[0] != "10-lan.network" {
				t.Fatalf("recovery files = %v, want only 10-lan.network", got)
			}
			if got := readFile(t, filepath.Join(dir, "10-lan.network")); got != networkdconfig.DefaultContent {
				t.Fatalf("default file = %q, want %q", got, networkdconfig.DefaultContent)
			}
			read, ok, err := Read(root)
			if err != nil || !ok || read.Source != "default" || read.Reason != state.Reason || len(read.Files) != 1 || read.Files[0] != "10-lan.network" {
				t.Fatalf("Read() = %+v, %v, %v", read, ok, err)
			}
		})
	}
}

func TestApplyIsIdempotentAndReplacesPreviousFiles(t *testing.T) {
	root := t.TempDir()
	writeGeneration(t, root, confextFiles{
		"etc/systemd/network/20-uplink.network":               "[Match]\nName=en*\n",
		"etc/systemd/network/20-uplink.network.d/50-dns.conf": "[Network]\nDNS=192.0.2.53\n",
	})
	first, err := Apply(root, testCmdline)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Apply(root, testCmdline)
	if err != nil {
		t.Fatal(err)
	}
	if first.Source != "generation" || second.Source != "generation" || len(second.Files) != 2 {
		t.Fatalf("states = %+v, %+v", first, second)
	}
	dir := filepath.Join(root, "run/systemd/network")
	if got := listTree(t, dir); len(got) != 3 {
		t.Fatalf("after repeat tree = %v, want the network unit, the drop-in directory and the drop-in", got)
	}

	// A later failure must not leave the earlier generation's files behind.
	if err := os.Remove(filepath.Join(confextDir(root, "katl-node"), "etc/systemd/network/20-uplink.network")); err != nil {
		t.Fatal(err)
	}
	third, err := Apply(root, testCmdline)
	if err != nil {
		t.Fatal(err)
	}
	if third.Source != "default" {
		t.Fatalf("third = %+v, want default", third)
	}
	if got := listTree(t, dir); len(got) != 1 || got[0] != "10-lan.network" {
		t.Fatalf("tree = %v, want only 10-lan.network", got)
	}
}

func TestClearRemovesOnlyRecordedFiles(t *testing.T) {
	root := t.TempDir()
	writeGeneration(t, root, confextFiles{
		"etc/systemd/network/20-uplink.network":               "[Match]\nName=en*\n",
		"etc/systemd/network/20-uplink.network.d/50-dns.conf": "[Network]\nDNS=192.0.2.53\n",
	})
	if _, err := Apply(root, testCmdline); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "run/systemd/network")
	other := filepath.Join(dir, "05-other.network")
	if err := os.WriteFile(other, []byte("[Match]\nName=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Clear(root); err != nil {
		t.Fatalf("Clear() error = %v", err)
	}

	if got := listTree(t, dir); len(got) != 1 || got[0] != "05-other.network" {
		t.Fatalf("tree after Clear = %v, want only the unrelated file", got)
	}
	if _, ok, err := Read(root); err != nil || ok {
		t.Fatalf("Read() after Clear = %v, %v", ok, err)
	}
	if got := listTree(t, filepath.Join(root, "run/katl/recovery-network")); len(got) != 0 {
		t.Fatalf("state directory = %v, want empty", got)
	}
	if err := Clear(root); err != nil {
		t.Fatalf("second Clear() error = %v", err)
	}
}

func TestDescription(t *testing.T) {
	tests := []struct {
		name  string
		state State
		want  string
	}{
		{
			name:  "generation",
			state: State{Source: "generation", GenerationID: "g1"},
			want:  "The node is on its recovery network: the network configuration of generation g1, applied without the rest of the generation",
		},
		{
			name:  "default",
			state: State{Source: "default", GenerationID: "g1", Reason: "SHA-256 mismatch"},
			want:  "The node is on its recovery network: DHCP on physical Ethernet links, because the network configuration of generation g1 could not be verified (SHA-256 mismatch). If the node normally uses a static address, read its current address from the node console and pass it with --endpoint",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.state.Description(); got != test.want {
				t.Fatalf("Description() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestClearStaysInsideRuntimeNetworkDir(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "run/systemd/keep")
	if err := os.MkdirAll(filepath.Dir(outside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, StatePath)
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{"source":"default","files":["../keep"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Clear(root); err != nil {
		t.Fatalf("Clear() error = %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("Clear removed a file outside /run/systemd/network: %v", err)
	}
}
