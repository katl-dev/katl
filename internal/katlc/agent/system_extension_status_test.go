package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle/bundletest"
	"github.com/katl-dev/katl/internal/targetfacts"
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

// A selection need not list the unit that timeSync.provider names, so its state
// is reported with the extension that replaces systemd-timesyncd.service.
func TestSystemExtensionStatusReportsTheTimeProvider(t *testing.T) {
	const provider, base = "chronyd.service", "systemd-timesyncd.service"

	for _, test := range []struct {
		name   string
		listed []manifest.SystemExtensionUnit
	}{
		{name: "named only by timeSync.provider"},
		{name: "also listed by the selection", listed: []manifest.SystemExtensionUnit{{Name: provider, Enable: true}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			spec := generation.GenerationSpec{
				APIVersion: generation.APIVersion, Kind: generation.SpecKind, GenerationID: "gen1", RuntimeVersion: "2026.11.6", CreatedAt: time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
				Root: generation.RootSelection{Slot: "root-a", PartitionUUID: "aaaaaaaa-1111-2222-3333-444444444444", RuntimeVersion: "2026.11.6", RuntimeInterface: "katl-runtime-1", Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("b", 64)},
				Boot: generation.BootSelection{UKIPath: "/efi/EFI/Linux/katl.efi", LoaderEntryPath: "loader/entries/katl-gen1.conf"},
			}
			configuration := validVolumeStatusManifest()
			records := bundletest.Select(t, root, &spec, &configuration.Node)
			records.Extensions[0].Record.Claims = []extensionfacts.Claim{{Kind: extensionfacts.ReplacesUnitClaim, Name: base}}
			records.Extensions[0].Record.Replacers = map[string]string{base: provider}
			configuration.Node.TimeSync.Provider = provider
			configuration.Node.SystemExtensions[0].Units = test.listed
			status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, spec.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if err := generation.WriteGeneration(root, spec, status, records); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(configuration)
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(root, generation.GenerationRecordsDir, "gen1/manifest.json"), string(data))
			systemctl := func(_ context.Context, argv []string, _ func(int)) ToolResult {
				if slices.Contains(argv, "show") && slices.Contains(argv, provider) {
					return ToolResult{Stdout: []byte("LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=exit-code\n")}
				}
				return ToolResult{}
			}

			got, err := nodeSystemExtensionStatus(t.Context(), root, "gen1", "gen1", targetfacts.Policy{}, systemctl)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || len(got[0].Units) != 1 {
				t.Fatalf("extension status = %v, want one unit", got)
			}
			if unit := got[0].Units[0]; unit.Name != provider || unit.ReplacesUnit != base || unit.ActiveState != "failed" {
				t.Fatalf("unit = %v, want failed %s replacing %s", unit, provider, base)
			}
		})
	}
}
