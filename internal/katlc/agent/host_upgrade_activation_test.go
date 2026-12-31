package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// A target that already matches stays the carried one: an operator's mask must
// not be undone, and a listed time service needs no new layer.
func TestUpgradeKeepsCurrentUnitActivation(t *testing.T) {
	const timeSync = "systemd-timesyncd.service"
	for _, test := range []struct {
		name  string
		wants string
		host  manifest.HostConfiguration
	}{
		{name: "masked", host: manifest.HostConfiguration{MaskedUnits: []string{timeSync}}},
		{name: "listed", wants: timeSync, host: manifest.HostConfiguration{EnabledUnits: []string{timeSync}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			const previous, candidate = "/var/lib/katl/generations/gen0/confext", "/var/lib/katl/generations/gen1/confext"
			writeCarriedActivation(t, filepath.Join(root, previous), test.wants)
			plan := katlosimage.HostUpgradePlan{
				Spec:            generation.GenerationSpec{Confexts: []generation.GeneratedConfext{{Name: "katl-node", Path: candidate, SHA256: "carried"}}},
				PreservedAssets: []katlosimage.PreservedAsset{{Kind: "confext", SourcePath: previous, TargetPath: candidate, SHA256: "carried"}},
			}

			work, err := (&Executor{Root: root}).prepareUpgradeActivation(&plan, manifest.NodeConfig{HostConfiguration: test.host})

			if err != nil || work != "" {
				t.Fatalf("work = %q, error = %v, want the carried layer", work, err)
			}
			if plan.Spec.Confexts[0].SHA256 != "carried" || plan.PreservedAssets[0].SourcePath != previous {
				t.Fatalf("plan = %+v, want the carried layer", plan)
			}
		})
	}
}

// writeCarriedActivation writes the unit activation target of a host
// configuration layer as releases up to v2027.1.1 rendered it.
func writeCarriedActivation(t *testing.T, confextDir, wants string) {
	t.Helper()
	path := filepath.Join(confextDir, "etc/systemd/system/katl-configured-units.target")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, "[Unit]\nDescription=Configured Katl systemd units\nDefaultDependencies=no\nWants="+wants+"\nRequires=\nAfter=\n")
}
