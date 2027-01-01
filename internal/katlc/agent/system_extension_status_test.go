package agent

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrecord"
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
		running   runningExtensions
		spec      generation.GenerationSpec
		active    bool
		mountPath string
	}{
		{name: "mounted", running: observedImage(), spec: spec, active: true, mountPath: mountPath},
		{name: "not as selected", running: observedImage("selected but not mounted"), spec: spec},
		{name: "selected for the next boot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.running.mounted = mounted

			got := extensionPayloadStatus(test.spec, spec, test.running, extension)[0]
			if !got.GetSelected() || got.GetActive() != test.active || got.GetMountPath() != test.mountPath || got.GetActivationPath() != "" {
				t.Fatalf("payload status = %v, want selected, active %t, mount %q and no activation path", got, test.active, test.mountPath)
			}
		})
	}

	// A payload is active only when systemd's report says it passed, whatever
	// is linked.
	for _, test := range []struct {
		name    string
		running runningExtensions
		state   string
	}{
		{name: "merged", running: observedImage(), state: "active"},
		{name: "not as selected", running: observedImage("selected but not merged"), state: "inactive"},
		{name: "not observed", running: runningExtensions{mergeUnknown: true}, state: "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := extensionPayloadStatus(spec, spec, test.running, extension)[0]
			activationPath := ""
			if test.state == "active" {
				activationPath = ref.ActivationPath
			}
			if got.GetActive() != (test.state == "active") || got.GetActivationPath() != activationPath || got.GetMountPath() != "" {
				t.Fatalf("payload status = %v, want active %t at %q", got, test.state == "active", activationPath)
			}
			if state := test.running.state(spec, extension); state != test.state {
				t.Fatalf("activation state = %q, want %q", state, test.state)
			}
		})
	}
}

func observedImage(failures ...string) runningExtensions {
	return runningExtensions{merge: generation.MergeObservation{Images: []generation.MergeImage{{
		Class: extensionrecord.Sysext, Name: "chrony", Failures: failures,
	}}}}
}
