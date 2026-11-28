package kernelmodule

import (
	"errors"
	"os"
	"testing"
)

func TestExtensionReleaseCompatibility(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "usr/lib/extension-release.d/extension-release.driver", "ID=katlos\nSYSEXT_LEVEL='katl-runtime-1'\n")
	if err := validateExtensionRelease(root, "driver.raw", "2026.9.1", "katl-runtime-1", "x86-64"); err != nil {
		t.Fatal(err)
	}
	if err := validateExtensionRelease(root, "another.raw", "2026.9.1", "katl-runtime-1", "x86-64"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("another.raw error = %v, want missing release record", err)
	}
}
