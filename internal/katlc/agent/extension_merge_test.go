package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/generation"
)

// mergeReports answers systemd's merge reports from what is linked under root,
// as on a system that merged exactly that, and passes other commands to next.
func mergeReports(root string, next ToolRunner) ToolRunner {
	return func(ctx context.Context, argv []string, started func(int)) ToolResult {
		if len(argv) != 3 || argv[2] != "--json=short" || (argv[1] != "status" && argv[1] != "list") {
			return next(ctx, argv, started)
		}
		dir := generation.DefaultExtensionsActivationDir
		if argv[0] == "systemd-confext" {
			dir = generation.DefaultConfextsActivationDir
		}
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ToolResult{Err: err}
		}
		names := []string{}
		listed := []map[string]string{}
		for _, entry := range entries {
			name := strings.TrimSuffix(entry.Name(), ".raw")
			target, err := os.Readlink(filepath.Join(root, dir, entry.Name()))
			if err != nil {
				return ToolResult{Err: err}
			}
			names = append(names, name)
			if err := mergeReleaseRecord(root, name, target); err != nil {
				return ToolResult{Err: err}
			}
			listed = append(listed, map[string]string{"name": name, "path": target})
		}
		var report any = listed
		if argv[1] == "status" {
			report = []map[string]any{{"hierarchy": "/usr", "extensions": names}}
		}
		data, err := json.Marshal(report)
		return ToolResult{Stdout: data, Err: err}
	}
}

// mergeReleaseRecord makes the release record of a merged image visible, as a
// merge does, from the inventory that a generation holds of that image.
func mergeReleaseRecord(root, name, target string) error {
	if info, err := os.Stat(filepath.Join(root, target)); err == nil && info.IsDir() {
		// A directory image carries its own release record.
		return mergeDirectoryRecord(root, name, target)
	}
	data, err := os.ReadFile(filepath.Join(root, target))
	if err != nil {
		// A link without an image is listed but carries no record.
		return nil
	}
	sum := sha256.Sum256(data)
	generations, err := os.ReadDir(filepath.Join(root, generation.GenerationRecordsDir))
	if err != nil {
		return err
	}
	for _, entry := range generations {
		records, err := generation.ReadExtensionRecords(root, entry.Name())
		if err != nil || records == nil {
			continue
		}
		for _, layer := range records.Layers {
			if layer.SHA256 != hex.EncodeToString(sum[:]) {
				continue
			}
			relative, err := extensionrecord.Path(layer.Image.Class, name)
			if err != nil {
				return err
			}
			var release strings.Builder
			for key, value := range layer.Image.ReleaseRecord {
				release.WriteString(string(key) + "=" + strconv.Quote(value) + "\n")
			}
			file := filepath.Join(root, relative)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				return err
			}
			return os.WriteFile(file, []byte(release.String()), 0o644)
		}
	}
	return nil
}

func mergeDirectoryRecord(root, name, target string) error {
	relative, err := extensionrecord.Path(extensionrecord.Confext, name)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(root, target, relative))
	if err != nil {
		return err
	}
	file := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o644)
}

// An apply must not stage a candidate that keeps an extension systemd skips in
// the running generation, since the candidate's boot would fail on it.
func TestRefuseSkippedExtensions(t *testing.T) {
	root, _, _, _ := kubeadmUpgradeFixture(t, "apply")
	spec, status, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	current := generation.RecordFromSplit(spec, status)
	// The selected sysexts are merged and the selected confext is not.
	run := mergeReports(root, func(context.Context, []string, func(int)) ToolResult { return ToolResult{} })

	err = refuseSkippedExtensions(context.Background(), root, current, current, run)
	if err == nil || !strings.Contains(err.Error(), "confext image katl-runtime") {
		t.Fatalf("keeping the skipped image = %v, want a refusal naming katl-runtime", err)
	}
	// Removing the extension is the way out.
	removed := current
	removed.BundledConfexts = nil
	if err := refuseSkippedExtensions(context.Background(), root, current, removed, run); err != nil {
		t.Fatalf("removing the skipped image = %v, want no refusal", err)
	}
}
