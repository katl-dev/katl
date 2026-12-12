package installer

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// Rejects any install or later generation writer that stores the node's
// management private key outside identity/management. The walk searches the
// whole state tree for the PEM body, so it also catches a copy in a record
// this test does not name.
func TestManagementKeyStaysInNodeIdentity(t *testing.T) {
	targetRoot := t.TempDir()
	record := *minimalRecord("2026.06.01-005")
	record.Boot.UKIPath = "/efi/EFI/Linux/katl.efi"
	manifestPath := writeManifest(t)
	install := &Context{
		ManifestPath:   manifestPath,
		StateDir:       t.TempDir(),
		TargetRoot:     targetRoot,
		BootRoot:       t.TempDir(),
		LoaderRecord:   &record,
		IdentityRandom: bytes.NewReader([]byte("0123456789abcdef")),
		Commands:       &NoopCommandRunner{},
		Store:          &MemoryStateStore{},
		Chown:          func(string, int, int) error { return nil },
	}
	file, err := os.Open(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	issued, err := manifest.Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	keyBody := pemBody(t, issued.Node.Identity.Management.ServerPrivateKey)

	if err := NewRunner(PreseededManifestPlan(), install).Run(context.Background()); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	identityKey := filepath.Join(targetRoot, "var/lib/katl/identity/management/server.key")
	if data, err := os.ReadFile(identityKey); err != nil || !bytes.Contains(data, []byte(keyBody)) {
		t.Fatalf("node identity lost the management key: %v", err)
	}
	assertKeyOnlyInIdentity(t, targetRoot, keyBody)

	// A later generation built from a manifest that still carries the
	// credentials in memory must not persist them either.
	if err := configapply.WriteGenerationManifest(targetRoot, "2026.06.01-006", issued); err != nil {
		t.Fatal(err)
	}
	assertKeyOnlyInIdentity(t, targetRoot, keyBody)
}

func pemBody(t *testing.T, pem string) string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(pem, "\n") {
		if line != "" && !strings.HasPrefix(line, "-----") {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("no PEM body in %q", pem)
	}
	return lines[0]
}

func assertKeyOnlyInIdentity(t *testing.T, root, keyBody string) {
	t.Helper()
	identityDir := filepath.Join(root, "var/lib/katl/identity/management")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path == identityDir {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(keyBody)) {
			t.Errorf("%s contains the management private key", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
