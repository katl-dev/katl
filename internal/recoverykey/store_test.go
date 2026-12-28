package recoverykey

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

var state = Volume{Cluster: "lab", Node: "worker-1", Name: "state"}

func TestPendingSavesOneKeyUntilActivated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "management", FileName)
	first := pending(t, path, state)
	saved := readFile(t, path)
	if !strings.Contains(saved, string(first.Key.Secret())) {
		t.Fatal("Pending() returned a key that is not in the file")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}

	if retry := pending(t, path, state); !retry.Key.Equal(first.Key) {
		t.Fatal("a retry replaced the pending key")
	}
	if got := readFile(t, path); got != saved {
		t.Fatalf("a retry rewrote the file:\n%s", got)
	}

	other := pending(t, path, Volume{Cluster: "lab", Node: "worker-1", Name: "data"})
	if other.Key.Equal(first.Key) {
		t.Fatal("two volumes share a key")
	}
	assertStates(t, path, state, map[string]State{string(first.Key.Secret()): Pending})
}

func TestActivateSupersedesWithoutForgetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	store := Open(path)
	old := pending(t, path, state)
	if err := store.Activate(state, old.Key, "uuid-1"); err != nil {
		t.Fatal(err)
	}
	replacement := pending(t, path, state)
	if replacement.Key.Equal(old.Key) {
		t.Fatal("Pending() returned the active key for a new volume")
	}
	// The active key stays active until the replacement is proven.
	assertStates(t, path, state, map[string]State{string(old.Key.Secret()): Active, string(replacement.Key.Secret()): Pending})

	for range 2 {
		if err := store.Activate(state, replacement.Key, "uuid-2"); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]State{string(old.Key.Secret()): Superseded, string(replacement.Key.Secret()): Active}
	assertStates(t, path, state, want)

	stranger, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	for name, activate := range map[string]func() error{
		"superseded":     func() error { return store.Activate(state, old.Key, "uuid-1") },
		"unsaved":        func() error { return store.Activate(state, stranger, "uuid-3") },
		"another volume": func() error { return store.Activate(Volume{"lab", "worker-2", "state"}, replacement.Key, "uuid-2") },
		"another UUID":   func() error { return store.Activate(state, replacement.Key, "uuid-3") },
	} {
		if err := activate(); err == nil {
			t.Errorf("Activate() accepted a %s key", name)
		}
	}
	assertStates(t, path, state, want)
}

func TestConcurrentPendingKeepsEveryKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	const volumes = 16
	var wait sync.WaitGroup
	for i := range volumes {
		wait.Go(func() {
			if _, err := Open(path).Pending(Volume{Cluster: "lab", Node: "worker-1", Name: string(rune('a' + i))}); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	entries, err := Open(path).Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != volumes {
		t.Fatalf("saved %d keys, want %d", len(entries), volumes)
	}
}

func TestStoreLeavesAFileItCannotTrustAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	entry := pending(t, path, state)
	secret := string(entry.Key.Secret())
	valid := readFile(t, path)

	for name, content := range map[string]string{
		"key in the wrong field": strings.Replace(valid, "createdAt: ", "createdAt: "+secret+" #", 1),
		"unknown state":          strings.Replace(valid, "state: pending", "state: retired", 1),
		"second document":        valid + "---\n" + valid,
		"duplicate pending":      valid + valid[strings.Index(valid, "    - cluster"):],
		"empty":                  "",
		"readable by others":     valid,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(0o600)
			if name == "readable by others" {
				mode = 0o644
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			_, err := Open(path).Pending(Volume{"lab", "worker-2", "state"})
			if err == nil {
				t.Fatal("Pending() added a key")
			}
			if strings.Contains(err.Error(), secret[:8]) {
				t.Fatalf("error shows the key: %v", err)
			}
			if got := readFile(t, path); got != content {
				t.Fatalf("file changed:\n%s", got)
			}
		})
	}
}

func TestStoreKeepsASymbolicLink(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "target.yaml"), filepath.Join(dir, FileName)
	pending(t, target, state)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	added := pending(t, link, Volume{"lab", "worker-2", "state"})
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link was replaced: %v, %v", info, err)
	}
	if !strings.Contains(readFile(t, target), string(added.Key.Secret())) {
		t.Fatal("the linked file did not receive the key")
	}
}

func TestStoreKeepsAnEncryptedFileEncrypted(t *testing.T) {
	for _, command := range []string{"sops", "age-keygen"} {
		workstationtest.Tool(t, command)
	}
	dir := t.TempDir()
	identity := filepath.Join(t.TempDir(), "age.key")
	run(t, "age-keygen", "-o", identity)
	recipient := strings.TrimSpace(run(t, "age-keygen", "-y", identity))
	t.Setenv("SOPS_AGE_KEY_FILE", identity)
	rules := filepath.Join(dir, ".sops.yaml")
	writeRules := func(extra string) {
		t.Helper()
		content := "creation_rules:\n  - path_regex: recovery-keys\\.yaml$\n    age: " + recipient + "\n" + extra
		if err := os.WriteFile(rules, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeRules("")

	path := filepath.Join(dir, FileName)
	first := pending(t, path, state)
	run(t, "sops", "encrypt", "--age", recipient, "--in-place", path)

	second := pending(t, path, Volume{"lab", "worker-2", "state"})
	if err := Open(path).Activate(state, first.Key, "uuid-1"); err != nil {
		t.Fatal(err)
	}
	encrypted := readFile(t, path)
	for _, key := range []Key{first.Key, second.Key} {
		if strings.Contains(encrypted, string(key.Secret())) {
			t.Fatal("a key is stored in plaintext")
		}
	}
	plaintext := run(t, "sops", "--decrypt", "--input-type", "yaml", "--output-type", "yaml", path)
	for _, key := range []Key{first.Key, second.Key} {
		if !strings.Contains(plaintext, string(key.Secret())) {
			t.Fatal("the encrypted file lost a key")
		}
	}

	stranger := filepath.Join(t.TempDir(), "other.key")
	run(t, "age-keygen", "-o", stranger)
	for name, change := range map[string]func(){
		"leave keys in plaintext": func() { writeRules("    encrypted_regex: ^cluster$\n") },
		"encrypt to another recipient": func() {
			recipient = strings.TrimSpace(run(t, "age-keygen", "-y", stranger))
			writeRules("")
		},
		"do not match": func() {
			if err := os.WriteFile(rules, []byte("creation_rules:\n  - path_regex: nothing$\n    age: "+recipient+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			change()
			if _, err := Open(path).Pending(Volume{"lab", "worker-3", "state"}); err == nil {
				t.Fatal("Pending() saved a key")
			}
			if readFile(t, path) != encrypted {
				t.Fatal("file changed")
			}
		})
	}
	if names, err := filepath.Glob(filepath.Join(dir, "*.tmp")); err != nil || len(names) != 0 {
		t.Fatalf("temporary files remain: %v, %v", names, err)
	}
}

func pending(t *testing.T, path string, volume Volume) Entry {
	t.Helper()
	entry, err := Open(path).Pending(volume)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func assertStates(t *testing.T, path string, volume Volume, want map[string]State) {
	t.Helper()
	entries, err := Open(path).Entries()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]State{}
	for _, entry := range entries {
		if entry.Volume == volume {
			got[string(entry.Key.Secret())] = entry.State
		}
	}
	if len(got) != len(want) {
		t.Fatalf("volume has %d keys, want %d", len(got), len(want))
	}
	for key, state := range want {
		if got[key] != state {
			t.Fatalf("a key is %q, want %q", got[key], state)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	var stderr bytes.Buffer
	command := exec.Command(name, args...)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("%s: %v: %s", name, err, stderr.String())
	}
	return string(output)
}
