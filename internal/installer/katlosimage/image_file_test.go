package katlosimage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/kernelmodule"
	"github.com/katl-dev/katl/internal/targetfacts"
	"github.com/katl-dev/katl/internal/workstationtest"
)

type imageFixture struct {
	index   Index
	release *extensionrelease.Manifest
	facts   *RuntimeTargetFacts
}

// write lays the fixture out as an image root and returns the root.
func (f *imageFixture) write(t *testing.T, role string, edit func(*imageFixture)) string {
	t.Helper()
	root, index := writeImagePayload(t, func(index *Index) { index.ImageRole = role })
	runtime := index.Components[0].SHA256
	*f = imageFixture{
		index: index,
		release: &extensionrelease.Manifest{Target: extensionrelease.Target{
			Version: index.Version, Architecture: index.Architecture, Flavour: "standard",
			RuntimeInterface: index.RuntimeInterface,
			Kernel:           kernelmodule.Target{Release: "6.12.0", RuntimeSHA256: runtime},
		}},
		facts: &RuntimeTargetFacts{RuntimeSHA256: runtime, Facts: targetfacts.Facts{
			SchemaVersion: 1, Architecture: index.Architecture,
			Interfaces: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 4, ContainerdShim: []int{2, 3}},
			Kernel:     targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
		}},
	}
	if edit != nil {
		edit(f)
	}
	if f.release != nil {
		writeFactsJSON(t, filepath.Join(root, ExtensionReleasePath), f.release)
	}
	if f.facts != nil {
		metadata := filepath.Join(root, RuntimeMetadataPath)
		if err := os.MkdirAll(filepath.Dir(metadata), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFactsJSON(t, metadata, map[string]any{"sha256": f.facts.RuntimeSHA256, "targetFacts": f.facts.Facts})
	}
	return root
}

func packImage(t *testing.T, root string) string {
	t.Helper()
	mksquashfs := workstationtest.Tool(t, "mksquashfs")
	workstationtest.Tool(t, "unsquashfs")
	image := filepath.Join(t.TempDir(), "image.squashfs")
	output, err := exec.Command(mksquashfs, root, image, "-noappend", "-quiet", "-no-progress", "-processors", "1").CombinedOutput()
	if err != nil {
		t.Fatalf("mksquashfs: %v: %s", err, output)
	}
	return image
}

func TestReadImageTargetFacts(t *testing.T) {
	for _, role := range []string{RoleInstall, RoleUpgrade} {
		t.Run(role, func(t *testing.T) {
			var fixture imageFixture
			root := fixture.write(t, role, nil)

			index, facts, err := ReadImageTargetFacts(packImage(t, root))
			if err != nil {
				t.Fatal(err)
			}
			if index.ImageRole != role || index.ExtensionRelease == nil {
				t.Fatalf("index = %+v", index)
			}
			if facts == nil || facts.RuntimeSHA256 != fixture.index.Components[0].SHA256 ||
				facts.Facts.Interfaces.ContainerdConfig != 4 || !reflect.DeepEqual(facts.Facts.Interfaces.ContainerdShim, []int{2, 3}) {
				t.Fatalf("facts = %+v", facts)
			}

			// The unpacked image must describe the same target.
			expected := expectedImage()
			expected.Role = role
			payload, err := ResolveDirectory(context.Background(), root, expected)
			if err != nil {
				t.Fatal(err)
			}
			unpacked, err := payload.TargetFacts()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(index, payload.Index) || !reflect.DeepEqual(facts, unpacked) {
				t.Fatalf("image file = %+v %+v, unpacked = %+v %+v", index, facts, payload.Index, unpacked)
			}
		})
	}
}

func TestReadImageTargetFactsWithoutFacts(t *testing.T) {
	var fixture imageFixture
	root := fixture.write(t, RoleInstall, func(f *imageFixture) { f.release, f.facts = nil, nil })

	index, facts, err := ReadImageTargetFacts(packImage(t, root))
	if err != nil || facts != nil || index.Version != fixture.index.Version {
		t.Fatalf("ReadImageTargetFacts = %+v, %+v, %v", index, facts, err)
	}
}

func TestTargetFactsFromNewerRelease(t *testing.T) {
	var fixture imageFixture
	root := fixture.write(t, RoleInstall, nil)
	writeFactsJSON(t, filepath.Join(root, RuntimeMetadataPath), map[string]any{
		"sha256":      fixture.index.Components[0].SHA256,
		"targetFacts": map[string]any{"schemaVersion": 2, "capabilities": map[string]any{}},
	})

	var newer *targetfacts.NewerSchemaError
	_, facts, err := ReadImageTargetFacts(packImage(t, root))
	if !errors.As(err, &newer) || facts != nil {
		t.Fatalf("ReadImageTargetFacts = %+v, %v; want newer target facts", facts, err)
	}

	payload, err := ResolveDirectory(context.Background(), root, expectedImage())
	if err != nil {
		t.Fatal(err)
	}
	newer = nil
	if unpacked, err := payload.TargetFacts(); !errors.As(err, &newer) || unpacked != nil {
		t.Fatalf("TargetFacts = %+v, %v; want newer target facts", unpacked, err)
	}
}

func TestReadImageTargetFactsRefuses(t *testing.T) {
	otherRuntime := strings.Repeat("b", 64)
	for _, test := range []struct {
		name  string
		role  string
		edit  func(*imageFixture)
		after func(root string) error
		want  string
	}{
		{name: "unknown role", role: "rescue", want: "KatlOS image role must be install"},
		{
			name: "release of another kernel", role: RoleInstall,
			edit: func(f *imageFixture) { f.release.Target.Kernel.Release = "6.12.9" },
			want: "kernel release does not match",
		},
		{
			name: "release of another runtime", role: RoleInstall,
			edit: func(f *imageFixture) { f.release.Target.Kernel.RuntimeSHA256, f.facts = otherRuntime, nil },
			want: "runtime",
		},
		{
			name: "facts of another runtime", role: RoleInstall,
			edit: func(f *imageFixture) { f.facts.RuntimeSHA256 = otherRuntime },
			want: "runtime digest",
		},
		{
			name: "unreadable metadata", role: RoleInstall,
			edit: func(f *imageFixture) { f.facts = nil },
			after: func(root string) error {
				return os.MkdirAll(filepath.Join(root, RuntimeMetadataPath), 0o755)
			},
			want: RuntimeMetadataPath,
		},
		{
			name: "unreadable release", role: RoleInstall,
			edit: func(f *imageFixture) { f.release = nil },
			after: func(root string) error {
				return os.MkdirAll(filepath.Join(root, ExtensionReleasePath), 0o755)
			},
			want: "read KatlOS extension release",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var fixture imageFixture
			root := fixture.write(t, test.role, test.edit)
			if test.after != nil {
				if err := test.after(root); err != nil {
					t.Fatal(err)
				}
			}

			_, facts, err := ReadImageTargetFacts(packImage(t, root))
			if err == nil || !strings.Contains(err.Error(), test.want) || facts != nil {
				t.Fatalf("ReadImageTargetFacts = %+v, %v, want %q", facts, err, test.want)
			}
		})
	}
}

func TestReadMember(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "present"), []byte("content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	image := packImage(t, root)

	if data, err := ReadMember(image, "present"); err != nil || string(data) != "content\n" {
		t.Fatalf("present member = %q, %v", data, err)
	}
	for _, member := range []string{"absent", "absent/child"} {
		if _, err := ReadMember(image, member); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s = %v, want fs.ErrNotExist", member, err)
		}
	}
	// A file that is not an image holds no verdict on its members.
	if _, err := ReadMember(filepath.Join(root, "present"), "absent"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("member of a file that is not an image = %v", err)
	}
}
