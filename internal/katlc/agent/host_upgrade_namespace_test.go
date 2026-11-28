package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/operation"
)

func TestPublishPreparedUpgradeIsCompleteAtVisibilityBoundary(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "var/lib/katl/artifacts/host-upgrade/prepare-test")
	privateRoot := filepath.Join(work, "state")
	writeResetGenerationZero(t, privateRoot)
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/generations"), 0o700); err != nil {
		t.Fatal(err)
	}
	digest, err := generation.DigestDirectory(filepath.Join(privateRoot, "var/lib/katl/generations/0"))
	if err != nil {
		t.Fatal(err)
	}

	if err := publishPreparedUpgrade(root, preparedUpgrade{work: work, root: privateRoot, result: preparedUpgradeResult{CandidateSHA256: digest}}, "0"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := generation.ReadGeneration(root, "0"); err != nil {
		t.Fatalf("published generation is incomplete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, "publish", "0")); !os.IsNotExist(err) {
		t.Fatalf("staging directory remains visible: %v", err)
	}
}

func TestSnapshotUpgradeSourceCopiesPlanningInputsOnly(t *testing.T) {
	root := t.TempDir()
	writeResetGenerationZero(t, root)
	if err := configapply.WriteGenerationManifest(root, "0", validVolumeStatusManifest()); err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteBootSelection(root, generation.BootSelectionRecord{
		APIVersion: generation.APIVersion, Kind: generation.BootSelectionKind,
		DefaultGenerationID: "0", ActiveGenerationID: "0", BootedGenerationID: "0",
		DefaultBootEntry: "loader/entries/katl-0.conf", BootedBootEntry: "loader/entries/katl-0.conf",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	clusterInput := filepath.Join(root, "var/lib/katl/cluster/kubeadm/control-plane/config.yaml")
	if err := os.MkdirAll(filepath.Dir(clusterInput), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clusterInput, []byte("kind: ClusterConfiguration\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(root, "var/lib/katl/generations/unrelated")
	if err := os.MkdirAll(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelated, "large-evidence"), []byte("unrelated"), 0o600); err != nil {
		t.Fatal(err)
	}
	operationDir := filepath.Join(root, "var/lib/katl/operations/old-operation")
	if err := os.MkdirAll(operationDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(operationDir, "record.json"), []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "state")
	handoff := generation.UpgradeHandoff{
		Version: generation.UpgradeHandoffVersion, OperationID: "upgrade-1",
		SourceGenerationID: "0", CandidateGenerationID: "1",
		ImageSHA256: strings.Repeat("a", 64), ImageSizeBytes: 1024,
		RootSlot: "root-b", RootPartitionUUID: "part-b", UKIPath: "/EFI/Linux/katl-root-b-1.efi",
		LoaderEntryPath: "loader/entries/katl-1.conf", CreatedAt: time.Now().UTC(),
	}

	if err := snapshotUpgradeSource(root, target, handoff); err != nil {
		t.Fatal(err)
	}
	if _, _, err := generation.ReadGeneration(target, "0"); err != nil {
		t.Fatalf("selected generation is incomplete: %v", err)
	}
	if _, err := generation.ReadBootSelection(target); err != nil {
		t.Fatalf("selected boot state is incomplete: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(target, "var/lib/katl/cluster/kubeadm/control-plane/config.yaml")); err != nil || string(got) != "kind: ClusterConfiguration\n" {
		t.Fatalf("installed kubeadm input = %q, %v", got, err)
	}
	for _, path := range []string{"var/lib/katl/generations/unrelated", "var/lib/katl/operations"} {
		if _, err := os.Stat(filepath.Join(target, path)); !os.IsNotExist(err) {
			t.Fatalf("snapshot retained unrelated input %s: %v", path, err)
		}
	}
}

func TestSnapshotUpgradeSourcePreservesBootstrapEvidence(t *testing.T) {
	for _, tc := range []struct {
		path  string
		isDir bool
	}{
		{path: "etc/kubernetes/admin.conf"},
		{path: "etc/kubernetes/manifests/kube-apiserver.yaml"},
		{path: "etc/kubernetes/kubelet.conf"},
		{path: "var/lib/kubelet/config.yaml"},
		{path: "var/lib/etcd/member", isDir: true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			source := t.TempDir()
			writeResetGenerationZero(t, source)
			if err := configapply.WriteGenerationManifest(source, "0", validVolumeStatusManifest()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(source, tc.path)
			if tc.isDir {
				writeTestFile(t, filepath.Join(path, "snap/db"), "etcd data")
			} else {
				writeTestFile(t, path, "bootstrap data")
			}

			target := filepath.Join(t.TempDir(), "state")
			if err := snapshotUpgradeSource(source, target, generation.UpgradeHandoff{SourceGenerationID: "0"}); err != nil {
				t.Fatal(err)
			}

			projected := filepath.Join(target, tc.path)
			info, err := os.Lstat(projected)
			if err != nil {
				t.Fatal(err)
			}
			if tc.isDir {
				entries, err := os.ReadDir(projected)
				if err != nil || len(entries) != 0 {
					t.Fatalf("projected directory contents = %v, %v, want an empty directory", entries, err)
				}
			} else if !info.Mode().IsRegular() || info.Size() != 0 {
				t.Fatalf("projected file mode = %v, size = %d, want an empty regular file", info.Mode(), info.Size())
			}
			for _, root := range []string{source, target} {
				state, err := inspectKubernetesNodeState(root, operation.Store{Root: filepath.Join(root, "var/lib/katl/operations")})
				if err != nil {
					t.Fatal(err)
				}
				if !state.bootstrapped || len(state.evidence) != 1 {
					t.Fatalf("node state under %s = %+v, want bootstrap detected from one path", root, state)
				}
			}
		})
	}
}

func TestCleanupHostUpgradeStorageKeepsRecentUploadAndDurableEvidence(t *testing.T) {
	root := t.TempDir()
	base := hostUpgradeArtifactRoot(root)
	now := time.Now().UTC()
	paths := map[string]string{
		"recent":    filepath.Join(base, "uploads", strings.Repeat("a", 64)+".squashfs"),
		"old":       filepath.Join(base, "uploads", strings.Repeat("b", 64)+".squashfs"),
		"partial":   filepath.Join(base, "uploads", ".upload.partial"),
		"scratch":   filepath.Join(base, "prepare-crash", "state"),
		"operation": filepath.Join(root, "var/lib/katl/operations/upgrade-1/record.json"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-2 * hostUpgradeArtifactRetention)
	if err := os.Chtimes(paths["old"], old, old); err != nil {
		t.Fatal(err)
	}

	run := func(_ context.Context, argv []string, _ func(int)) ToolResult {
		if argv[0] != "systemctl" {
			t.Fatalf("unexpected scratch cleanup command %v", argv)
		}
		if argv[1] == "show" {
			return ToolResult{Stdout: []byte("LoadState=not-found\nActiveState=inactive\n")}
		}
		return ToolResult{}
	}
	if err := cleanupHostUpgradeStorage(context.Background(), root, "", run, now); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old", "partial", "scratch"} {
		if _, err := os.Stat(paths[name]); !os.IsNotExist(err) {
			t.Fatalf("temporary %s remains: %v", name, err)
		}
	}
	for _, name := range []string{"recent", "operation"} {
		if _, err := os.Stat(paths[name]); err != nil {
			t.Fatalf("retained %s was removed: %v", name, err)
		}
	}
}

func TestPublishPreparedUpgradeRejectsIncompleteCandidate(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "var/lib/katl/artifacts/host-upgrade/prepare-test")
	privateRoot := filepath.Join(work, "state")
	writeResetGenerationZero(t, privateRoot)
	if err := os.Remove(filepath.Join(privateRoot, "var/lib/katl/generations/0/status.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "var/lib/katl/generations"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := publishPreparedUpgrade(root, preparedUpgrade{work: work, root: privateRoot}, "0"); err == nil {
		t.Fatal("incomplete candidate was published")
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/katl/generations/0")); !os.IsNotExist(err) {
		t.Fatalf("partial candidate appeared in live generation directory: %v", err)
	}
}

func TestCopyUpgradeTreePreservesConfextDigest(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(source, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "etc", "hostname"), []byte("cp-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, err := generation.DigestDirectory(source)
	if err != nil {
		t.Fatal(err)
	}

	if err := copyUpgradeTree(source, target); err != nil {
		t.Fatal(err)
	}
	got, err := generation.DigestDirectory(target)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("copied confext digest = %s, want %s", got, want)
	}
	for _, dir := range []string{target, filepath.Join(target, "etc")} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("copied confext directory %s mode = %04o, want 0755", dir, info.Mode().Perm())
		}
	}
}
