package secretfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCreateNeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "secret.yaml")
	if err := Create(path, []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	if err := Create(path, []byte("a: 2\n")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second Create() error = %v, want os.ErrExist", err)
	}
	assertFile(t, path, "a: 1\n")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
	}
	if names, err := os.ReadDir(filepath.Dir(path)); err != nil || len(names) != 1 {
		t.Fatalf("directory holds %v, %v; want only the secret file", names, err)
	}
}

// A second name for the old file shows whether Replace wrote into it, which a
// crash could leave half done.
func TestReplaceLeavesTheOldFileWhole(t *testing.T) {
	dir := t.TempDir()
	path, old := filepath.Join(dir, "secret.yaml"), filepath.Join(dir, "old")
	if err := Create(path, []byte("a: 1\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, old); err != nil {
		t.Fatal(err)
	}
	if err := Replace(path, []byte("a: 2\n")); err != nil {
		t.Fatal(err)
	}
	assertFile(t, old, "a: 1\n")
	assertFile(t, path, "a: 2\n")
}

func TestReadRefusesPlaintextOthersCanRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.yaml")
	if err := os.WriteFile(path, []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o604} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if data, _, err := Read("test secrets", path); err == nil || data != nil {
			t.Fatalf("Read() at mode %04o = %q, %v; want a refusal", mode, data, err)
		}
	}
}

// The fixtures follow the metadata sops writes. Only a change of who can
// decrypt may be reported.
func TestSameRecipients(t *testing.T) {
	const base = `
sops:
  age:
    - recipient: age1a
      enc: one
    - recipient: age1b
      enc: two
  kms:
    - arn: arn:aws:kms:key-1
      created_at: "2026-01-01T00:00:00Z"
      enc: three
  lastmodified: "2026-01-01T00:00:00Z"
  mac: ENC[one]
  version: 3.9.0
`
	const grouped = `
sops:
  shamir_threshold: 2
  key_groups:
    - age:
        - recipient: age1a
          enc: one
    - pgp:
        - fp: ABCD
          enc: two
`
	for name, test := range map[string]struct {
		a, b string
		same bool
	}{
		"re-encrypted": {base, `
sops:
  kms:
    - arn: arn:aws:kms:key-1
      created_at: "2026-02-02T00:00:00Z"
      enc: other
  age:
    - recipient: age1b
      enc: other
    - recipient: age1a
      enc: other
  pgp: []
  hc_vault: null
  encrypted_regex: ^key$
  lastmodified: "2026-02-02T00:00:00Z"
  mac: ENC[two]
  version: 3.13.0
`, true},
		"age recipient removed": {base, strings.Replace(base, "    - recipient: age1b\n      enc: two\n", "", 1), false},
		"KMS key changed":       {base, strings.Replace(base, "key-1", "key-2", 1), false},
		"new key type":          {base, base + "  later_kms:\n    - id: x\n", false},
		"threshold changed":     {grouped, strings.Replace(grouped, "shamir_threshold: 2", "shamir_threshold: 1", 1), false},
		"groups merged":         {grouped, strings.Replace(grouped, "    - pgp:", "      pgp:", 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			same, err := SameRecipients([]byte(test.a), []byte(test.b))
			if err != nil || same != test.same {
				t.Fatalf("SameRecipients() = %t, %v; want %t", same, err, test.same)
			}
		})
	}
}

func assertFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}
