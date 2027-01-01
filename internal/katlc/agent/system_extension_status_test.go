package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// Status names only paths that exist on the node. A mounted payload has no link
// at its activation path.
func TestExtensionPayloadStatusPaths(t *testing.T) {
	digest := strings.Repeat("a", 64)
	ref := generation.ExtensionRef{
		Name:           "registry.example/chrony#chrony.raw",
		Path:           "/var/lib/katl/generations/gen1/sysext/chrony.raw",
		ActivationPath: "/run/extensions/chrony.raw",
		SHA256:         digest,
	}
	extension := manifest.SystemExtension{Payloads: []manifest.SystemExtensionPayloadRef{{
		Name: "chrony.raw", Role: "systemd-sysext", Digest: "sha256:" + digest,
	}}}
	spec := generation.GenerationSpec{Sysexts: []generation.ExtensionRef{ref}}
	mounted := []generation.MountedExtension{{ID: "chrony", Ref: ref}}
	mountPath := "/run/katl/extensions/chrony/" + digest

	for _, test := range []struct {
		name      string
		mountinfo string
		running   generation.GenerationSpec
		active    bool
		mountPath string
	}{
		{name: "mounted", mountinfo: "90 1 7:0 / " + mountPath + " ro - erofs /dev/loop0 ro\n", running: spec, active: true, mountPath: mountPath},
		{name: "not mounted", running: spec},
		{name: "selected for the next boot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			info := filepath.Join(root, "proc/self/mountinfo")
			if err := os.MkdirAll(filepath.Dir(info), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, info, test.mountinfo)

			got := extensionPayloadStatus(root, test.running, spec, mounted, extension)[0]
			if !got.GetSelected() || got.GetActive() != test.active || got.GetMountPath() != test.mountPath || got.GetActivationPath() != "" {
				t.Fatalf("payload status = %v, want selected, active %t, mount %q and no activation path", got, test.active, test.mountPath)
			}
		})
	}

	t.Run("merged", func(t *testing.T) {
		root := t.TempDir()
		for _, name := range []string{ref.Path, ref.ActivationPath} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeTestFile(t, filepath.Join(root, ref.Path), "image")
		merged := ref
		merged.SHA256 = strings.TrimPrefix(digestStatusBytes([]byte("image")), "sha256:")
		running := generation.GenerationSpec{Sysexts: []generation.ExtensionRef{merged}}
		payload := manifest.SystemExtension{Payloads: []manifest.SystemExtensionPayloadRef{{
			Name: "chrony.raw", Role: "systemd-sysext", Digest: "sha256:" + merged.SHA256,
		}}}

		if got := extensionPayloadStatus(root, running, running, nil, payload)[0]; got.GetActivationPath() != "" {
			t.Fatalf("activation path before the link exists = %q, want none", got.GetActivationPath())
		}
		if err := os.Symlink(ref.Path, filepath.Join(root, ref.ActivationPath)); err != nil {
			t.Fatal(err)
		}
		got := extensionPayloadStatus(root, running, running, nil, payload)[0]
		if !got.GetActive() || got.GetActivationPath() != ref.ActivationPath || got.GetMountPath() != "" {
			t.Fatalf("payload status = %v, want active at %s", got, ref.ActivationPath)
		}
	})
}
