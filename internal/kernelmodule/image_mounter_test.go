package kernelmodule

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/imagemount"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestImageMounterSharedByBothPaths(t *testing.T) {
	workstationtest.Tool(t, "mksquashfs")
	workstationtest.Tool(t, "unsquashfs")
	// The tree has only the record named for the generated index, so
	// PrepareImages rejects its use under another name after mounting it.
	tree := t.TempDir()
	writeModuleFile(t, tree, "usr/lib/modules/6.12.1/modules.dep", "")
	writeModuleFile(t, tree, "usr/lib/extension-release.d/extension-release."+IndexExtensionName, "ID=katlos\n")
	image := squashImage(t, tree)
	image.Name = "example.raw"

	// Each path reports whether it returned anything usable.
	paths := []struct {
		name    string
		rejects string
		open    func(t *testing.T, image Image, scratch string) (bool, error)
	}{
		{
			name:    "prepare",
			rejects: "release metadata",
			open: func(t *testing.T, image Image, scratch string) (bool, error) {
				prepared, err := PrepareImages(context.Background(), ImageRequest{
					Target:           Target{Release: "6.12.1", RuntimeSHA256: strings.Repeat("a", 64)},
					RuntimeInterface: "katl-runtime-1",
					Architecture:     "x86_64",
					Bundles:          []BundleImages{{Name: "example-driver", Images: []Image{image}}},
					WorkDir:          scratch,
				})
				return prepared.Path != "" || prepared.Inventory != nil, err
			},
		},
		{
			name: "inventory",
			open: func(t *testing.T, image Image, scratch string) (bool, error) {
				t.Setenv("TMPDIR", scratch)
				facts, err := ReadIndexFacts(context.Background(), image.Path, image.SHA256, IndexExtensionName+".raw")
				return facts.Paths != nil, err
			},
		},
	}
	fault := errors.New("injected fault")
	for _, path := range paths {
		for _, test := range []struct {
			name       string
			digest     string
			mountErr   error
			unmountErr error
			mounts     int
		}{
			{name: "digest mismatch", digest: strings.Repeat("b", 64)},
			{name: "mounted", mounts: 1},
			{name: "failed mount", mountErr: fault, mounts: 1},
			{name: "failed unmount", unmountErr: fault, mounts: 1},
		} {
			t.Run(path.name+"/"+test.name, func(t *testing.T) {
				mounts := useFakeMounts(t)
				mounts.mountErr, mounts.unmountErr = test.mountErr, test.unmountErr
				input := image
				if test.digest != "" {
					input.SHA256 = test.digest
				}
				scratch := t.TempDir()

				usable, err := path.open(t, input, scratch)

				switch {
				case test.digest != "":
					if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
						t.Fatalf("error = %v, want a digest refusal", err)
					}
				case test.mountErr != nil || test.unmountErr != nil:
					if !errors.Is(err, fault) {
						t.Fatalf("error = %v, want the mount fault", err)
					}
				case path.rejects != "":
					if err == nil || !strings.Contains(err.Error(), path.rejects) {
						t.Fatalf("error = %v, want %q", err, path.rejects)
					}
				case err != nil:
					t.Fatal(err)
				}
				if want := err == nil; usable != want {
					t.Fatalf("usable result = %t with error %v", usable, err)
				}
				if mounts.attempts != test.mounts {
					t.Fatalf("mount attempts = %d, want %d", mounts.attempts, test.mounts)
				}
				// Scratch survives only while something may still be mounted in it.
				retained := 0
				if test.unmountErr != nil {
					retained = 1
				}
				entries, readErr := os.ReadDir(scratch)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if imagemount.Retained(err) != (retained == 1) || len(mounts.mounted) != retained || len(entries) != retained {
					t.Fatalf("retained = %t, mounted = %v, scratch = %v", imagemount.Retained(err), mounts.mounted, entries)
				}
			})
		}
	}
}

// fakeMounts stands in for the commands that mount and release images. Mounting
// unpacks the squashfs image into the mount point.
type fakeMounts struct {
	mounted    map[string]bool
	attempts   int
	mountErr   error
	unmountErr error
}

func useFakeMounts(t *testing.T) *fakeMounts {
	t.Helper()
	fake := &fakeMounts{mounted: map[string]bool{}}
	privileged, commands := mountPrivileged, mountCommands
	mountPrivileged = func() (bool, error) { return true, nil }
	mountCommands = fake
	t.Cleanup(func() { mountPrivileged, mountCommands = privileged, commands })
	return fake
}

func (f *fakeMounts) Run(ctx context.Context, name string, args ...string) error {
	target := args[len(args)-1]
	switch {
	case name == "mountpoint":
		if f.mounted[target] {
			return nil
		}
		return notMounted{}
	case name == "systemd-dissect" && args[0] == "--umount":
		if f.unmountErr != nil {
			return f.unmountErr
		}
		delete(f.mounted, target)
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		return os.Mkdir(target, 0o700)
	case name == "systemd-dissect":
		f.attempts++
		f.mounted[target] = true
		output, err := exec.CommandContext(ctx, "unsquashfs", "-no-progress", "-force", "-dest", target, args[len(args)-2]).CombinedOutput()
		if err != nil {
			return fmt.Errorf("unpack image: %w: %s", err, output)
		}
		return f.mountErr
	}
	return fmt.Errorf("unexpected command %s %q", name, args)
}

// notMounted is the status mountpoint(1) exits with for a plain directory.
type notMounted struct{}

func (notMounted) Error() string { return "not a mountpoint" }
func (notMounted) ExitCode() int { return 32 }
