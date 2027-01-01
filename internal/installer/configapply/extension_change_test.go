package configapply

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/pathinventory"
)

func TestPlanExtensionChange(t *testing.T) {
	node := &switchNode{t: t, root: t.TempDir(), images: map[string]map[string]string{}}
	generation.SetWriterVersion("test")
	node.writeMountinfo("")
	node.writeGeneration("v1", "v1", "chronyd.service", "helper.service", "old.service")
	node.writeGeneration("v2", "v2", "chronyd.service", "helper.service")

	provideWorker := func(r *extensionfacts.Record) {
		r.Images[0].Paths["usr/lib/systemd/system/worker@.service"] = pathinventory.Entry{Type: pathinventory.File}
	}
	enableWorker := func(_, desired *manifest.Manifest) {
		extension := &desired.Node.SystemExtensions[0]
		extension.Units = append(extension.Units, manifest.SystemExtensionUnit{Name: "worker@a.service", Enable: true})
	}

	for name, test := range map[string]struct {
		candidate func(*extensionfacts.Record)
		install   bool
		remove    bool
		selection func(current, desired *manifest.Manifest)
		live      bool
		reason    string
		effects   []string
	}{
		"daemon update": {
			live: true,
			effects: []string{
				"update system extension registry.example/chrony",
				"restart systemd unit chronyd.service", "restart systemd unit helper.service", "stop systemd unit old.service",
			},
		},
		"install": {
			install: true, live: true,
			effects: []string{
				"install system extension registry.example/chrony",
				"start systemd unit chronyd.service", "start systemd unit helper.service", "stop systemd unit " + timesync,
			},
		},
		"removal": {
			remove: true, live: true,
			effects: []string{
				"remove system extension registry.example/chrony",
				"stop systemd unit chronyd.service", "stop systemd unit helper.service", "stop systemd unit old.service",
				"start systemd unit " + timesync,
			},
		},
		"another extension's unit enabled by the same apply": {
			selection: func(current, desired *manifest.Manifest) {
				other := manifest.SystemExtension{Bundle: "registry.example/bird:v1"}
				current.Node.SystemExtensions = append(current.Node.SystemExtensions, other)
				other.Units = []manifest.SystemExtensionUnit{{Name: "bird.service", Enable: true}}
				desired.Node.SystemExtensions = append(desired.Node.SystemExtensions, other)
			},
			reason: "units or configuration of system extension",
			effects: []string{
				"update system extension registry.example/chrony",
				"restart systemd unit chronyd.service", "restart systemd unit helper.service", "stop systemd unit old.service",
			},
		},
		"host configuration in the same apply": {
			selection: func(_, desired *manifest.Manifest) {
				desired.Node.HostConfiguration.EnabledUnits = []string{"bluetooth.service"}
			},
			reason: "also changes the host configuration",
			effects: []string{
				"update system extension registry.example/chrony",
				"restart systemd unit chronyd.service", "restart systemd unit helper.service", "stop systemd unit old.service",
			},
		},
		"sysctl file of the updated extension": {
			selection: func(_, desired *manifest.Manifest) {
				content := "vm.swappiness = 1\n"
				desired.Node.SystemExtensions[0].Configuration.Files = []manifest.HostConfigurationFile{{Path: "/etc/sysctl.d/90-chrony.conf", Content: &content}}
			},
			reason: "restarting its units does not apply",
		},
		"install that enables a template instance": {
			install: true, live: true, selection: enableWorker, candidate: provideWorker,
			effects: []string{
				"install system extension registry.example/chrony",
				"start systemd unit chronyd.service", "start systemd unit helper.service", "stop systemd unit " + timesync,
				"start systemd unit worker@a.service",
			},
		},
		"update that enables a template instance": {
			live: true, selection: enableWorker, candidate: provideWorker,
			effects: []string{
				"update system extension registry.example/chrony",
				"restart systemd unit chronyd.service", "restart systemd unit helper.service", "stop systemd unit old.service",
				"start systemd unit worker@a.service",
			},
		},
		"containerd configuration": {
			candidate: func(r *extensionfacts.Record) {
				r.Claims = append(r.Claims, extensionfacts.Claim{Kind: "containerd.runtime", Name: "kata"})
			},
			reason: "it configures containerd",
		},
		"containerd drop-in without a handler": {
			candidate: func(r *extensionfacts.Record) {
				content := []byte("version = 3\n")
				sum := sha256.Sum256(content)
				r.HookedFiles = append(r.HookedFiles, extensionfacts.HookedFile{Path: "etc/containerd/conf.d/50-chrony.toml", SHA256: hex.EncodeToString(sum[:]), Content: content})
			},
			reason: "it configures containerd",
		},
		"containerd shim": {
			candidate: func(r *extensionfacts.Record) {
				r.Images[0].Paths["usr/bin/containerd-shim-kata-v2"] = pathinventory.Entry{Type: pathinventory.Symlink}
			},
			reason: "it provides a containerd shim",
		},
		"merged bundle": {
			candidate: func(r *extensionfacts.Record) { r.ArtifactKind = "katl.system-extension.v1" },
			reason:    "merged into the OS",
		},
	} {
		t.Run(name, func(t *testing.T) {
			current, err := ReadGenerationManifest(node.root, "v1")
			if err != nil {
				t.Fatal(err)
			}
			desired, err := ReadGenerationManifest(node.root, "v2")
			if err != nil {
				t.Fatal(err)
			}
			records, err := generation.ReadExtensionRecords(node.root, "v2")
			if err != nil {
				t.Fatal(err)
			}
			source := "v1"
			if test.candidate != nil {
				test.candidate(&records.Extensions[0].Record)
			}
			if test.install {
				node.writeGeneration("none", "")
				source, current = "none", manifest.Manifest{}
			}
			if test.remove {
				desired.Node.SystemExtensions, records.Extensions = nil, nil
			}
			if test.selection != nil {
				test.selection(&current, &desired)
			}
			request := TrustedBundleRequest{Root: node.root, CurrentRecord: generation.Record{GenerationID: source}, CurrentManifest: current}

			change, err := request.planExtensionChange(desired.Node, *records)
			if err != nil {
				t.Fatal(err)
			}

			if change.live != test.live {
				t.Errorf("live = %t, want %t (reasons %v)", change.live, test.live, change.reasons)
			}
			if test.reason != "" && !strings.Contains(strings.Join(change.reasons, "\n"), test.reason) {
				t.Errorf("reasons = %q, want %q", change.reasons, test.reason)
			}
			var effects []string
			for _, effect := range change.effects {
				effects = append(effects, effect.Action+" "+effect.Target)
			}
			if !slices.Equal(effects, test.effects) {
				t.Errorf("effects = %q, want %q", effects, test.effects)
			}
		})
	}
}
