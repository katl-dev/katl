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
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle/bundletest"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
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
// the running generation, since the candidate's boot would fail on it. Removing
// the extension is the way out.
func TestApplyRefusesToKeepASkippedExtension(t *testing.T) {
	var image generation.ExtensionRef
	root, _, _, _ := kubeadmUpgradeFixture(t, "apply", func(root string, spec *generation.GenerationSpec, node *manifest.NodeConfig) generation.ExtensionRecords {
		records := bundletest.Select(t, root, spec, node)
		image = spec.Sysexts[len(spec.Sysexts)-1]
		return records
	})
	writeTestFile(t, filepath.Join(root, "var/lib/katl/identity/machine-id"), testMachineID+"\n")
	writeKernelParameter(t, root, "net.ipv4.ip_forward", "0")
	spec, state, err := generation.ReadGeneration(root, "gen0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := generation.ApplyActivation(root, generation.RecordFromSplit(spec, state)); err != nil {
		t.Fatal(err)
	}
	// systemd skips the selected image. The fixture's confexts carry no release
	// record to merge, and the change under test selects none of them.
	if err := os.Remove(filepath.Join(root, image.ActivationPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, generation.DefaultConfextsActivationDir)); err != nil {
		t.Fatal(err)
	}
	// The fixture's own operations are unfinished upgrades.
	store, err := operation.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := &testServer{Server: NewServer(root, store)}
	server.EnrollmentID = testEnrollmentID
	server.InventoryNodeName = testInventoryNodeName
	server.RunBootHealthStatus = nil
	server.BootMover, _ = newBootMover(t, root, "boot-1", "gen0")
	server.RunSystemExtensionStatus = mergeReports(root, func(context.Context, []string, func(int)) ToolResult { return ToolResult{} })
	executor := newExecutorFor(server.BootMover, root, store, server.AgentStartID)
	executor.Async = false
	server.Dispatcher = executor

	document := func(spec string) string {
		return "apiVersion: katl.dev/v1alpha1\nkind: NodeConfigurationChange\nmetadata:\n  sourceID: operator\n  desiredVersion: \"2\"\napply:\n  mode: auto\nspec:\n" + spec
	}
	plan := func(id, document string) *agentapi.ConfigValidationResult {
		t.Helper()
		result, err := server.ValidateConfig(context.Background(), &agentapi.ValidateConfigRequest{
			ApiVersion: APIVersion, Kind: "ValidateConfigRequest", ClientRequestId: id, Actor: "test",
			ApplyMode: generation.ApplyModeAuto, CandidateGenerationId: id, ConfigYaml: document,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	keep := document("  clusterDefaults:\n    hostConfiguration:\n      sets:\n        forwarding:\n          files:\n            - path: /etc/sysctl.d/80-forwarding.conf\n              content: \"net.ipv4.ip_forward = 1\"\n")
	if got := plan("keep", keep); got.Accepted || !strings.Contains(got.FailureReason, "sysext image driver") {
		t.Fatalf("plan keeping the skipped image = %+v, want a refusal naming driver", got)
	}
	_, err = server.ApplyGeneration(context.Background(), &agentapi.GenerationApplyRequest{
		ApiVersion: APIVersion, Kind: "GenerationApplyRequest", ClientRequestId: "apply", Actor: "test",
		CandidateGenerationId: "apply", ConfigYaml: keep,
	})
	if err == nil || !strings.Contains(err.Error(), "sysext image driver") {
		t.Fatalf("apply keeping the skipped image = %v, want a refusal naming driver", err)
	}
	remove := document("  systemExtensionSelections:\n    - bundle: registry.example/driver@sha256:" + strings.Repeat("a", 64) + "\n      state: absent\n")
	if got := plan("remove", remove); !got.Accepted {
		t.Fatalf("plan removing the skipped image = %+v, want accepted", got)
	}
}
