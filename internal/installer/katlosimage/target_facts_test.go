package katlosimage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestUpgradeTargetFacts(t *testing.T) {
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(source, targetfacts.RecordPath)), 0o755); err != nil {
		t.Fatal(err)
	}
	facts := targetfacts.Facts{
		SchemaVersion: 1, Architecture: "x86_64",
		Interfaces: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 3, ContainerdShim: []int{2}},
		Kernel:     targetfacts.Kernel{Flavour: "standard", Release: "6.12.0"},
	}
	writeFactsJSON(t, filepath.Join(source, targetfacts.RecordPath), facts)

	root, index := writeImagePayload(t, func(index *Index) {
		index.ImageRole = RoleUpgrade
	})
	payload, err := ResolveStagingDirectory(context.Background(), root, expectedUpgradeImage())
	if err != nil {
		t.Fatal(err)
	}

	legacy, err := payload.TargetFacts()
	if err != nil || legacy != nil {
		t.Fatalf("legacy target facts = %+v, %v", legacy, err)
	}

	facts.Interfaces.ContainerdConfig = 4
	facts.Interfaces.ContainerdShim = []int{2, 3}
	facts.BaseGroups = []string{"target-only"}
	metadata := filepath.Join(root, RuntimeMetadataPath)
	if err := os.MkdirAll(filepath.Dir(metadata), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFactsJSON(t, metadata, map[string]any{"sha256": index.Components[0].SHA256})
	if legacy, err := payload.TargetFacts(); err != nil || legacy != nil {
		t.Fatalf("legacy runtime metadata facts = %+v, %v", legacy, err)
	}
	writeFactsJSON(t, metadata, map[string]any{"sha256": index.Components[0].SHA256, "targetFacts": facts})
	result, err := payload.TargetFacts()
	if err != nil {
		t.Fatal(err)
	}
	installed, err := targetfacts.Read(source)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || result.Facts.Interfaces.ContainerdConfig != 4 ||
		installed.Interfaces.ContainerdConfig != 3 || result.RuntimeSHA256 != payload.Runtime.SHA256 ||
		len(result.Facts.BaseGroups) != 1 || result.Facts.BaseGroups[0] != "target-only" {
		t.Fatalf("target facts = %+v, source = %+v", result, installed)
	}

	writeFactsJSON(t, metadata, map[string]any{"sha256": strings.Repeat("b", 64), "targetFacts": facts})
	if _, err := payload.TargetFacts(); err == nil || !strings.Contains(err.Error(), "runtime digest") {
		t.Fatalf("target facts bound to wrong runtime: %v", err)
	}
}

func writeFactsJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
