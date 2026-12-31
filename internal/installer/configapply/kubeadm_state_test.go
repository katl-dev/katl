package configapply

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/kubeadmconfig"
)

func TestGenerationKubeadmConfigFollowsGenerationAncestry(t *testing.T) {
	root := t.TempDir()
	writeKubeadmStateGeneration(t, root, "generation-bootstrap", "")
	writeKubeadmStateGeneration(t, root, "generation-host-config", "generation-bootstrap")
	want := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n"
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{{
		RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml",
		Content:    []byte(want),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGenerationKubeadmConfig(root, "generation-bootstrap", nodeInput(t, plan)); err != nil {
		t.Fatal(err)
	}

	got, source, err := ReadEffectiveGenerationKubeadmConfig(root, "generation-host-config", "control-plane", manifestWithKubeadm().Node)
	if err != nil {
		t.Fatal(err)
	}
	if source != "generation-bootstrap" || string(got.Plan().Config.Content) != want {
		t.Fatalf("effective kubeadm input = source %q content %q", source, got.Plan().Config.Content)
	}
}

func TestGenerationKubeadmConfigRejectsAncestryCycle(t *testing.T) {
	root := t.TempDir()
	writeKubeadmStateGeneration(t, root, "generation-a", "generation-b")
	writeKubeadmStateGeneration(t, root, "generation-b", "generation-a")

	_, _, err := ReadEffectiveGenerationKubeadmConfig(root, "generation-a", "control-plane", manifestWithKubeadm().Node)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("ReadEffectiveGenerationKubeadmConfig() error = %v, want cycle", err)
	}
}

func TestGenerationKubeadmConfigRejectsUnsafeRef(t *testing.T) {
	_, _, err := ReadEffectiveGenerationKubeadmConfig(t.TempDir(), "generation-a", "../control-plane", manifestWithKubeadm().Node)
	if err == nil || !strings.Contains(err.Error(), "single path segment") {
		t.Fatalf("ReadEffectiveGenerationKubeadmConfig() error = %v, want unsafe ref", err)
	}
}

func writeKubeadmStateGeneration(t *testing.T, root, id, previous string) {
	t.Helper()
	createdAt := time.Date(2026, 7, 24, 19, 0, 0, 0, time.UTC)
	spec := generation.GenerationSpec{
		APIVersion: generation.APIVersion, Kind: generation.SpecKind,
		GenerationID: id, PreviousGenerationID: previous,
		RuntimeVersion: "2026.7.0", CreatedAt: createdAt,
		Root: generation.RootSelection{
			Slot: "root-a", PartitionUUID: "aaaaaaaa-1111-2222-3333-444444444444",
			RuntimeVersion: "2026.7.0", RuntimeInterface: "katl-runtime-1",
			Architecture: "x86_64", RuntimeArtifactSHA256: strings.Repeat("a", 64),
		},
		Boot: generation.BootSelection{
			UKIPath: "/efi/EFI/Linux/katl_2026.7.0.efi",
		},
	}
	status, err := generation.NewGenerationStatus(spec, generation.CommitStateCommitted, generation.BootStateGood, generation.HealthStateHealthy, createdAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := generation.WriteGeneration(root, spec, status, generation.ExtensionRecords{}); err != nil {
		t.Fatal(err)
	}
}

func TestKubeadmInputOwnership(t *testing.T) {
	root := t.TempDir()
	plan, err := kubeadmconfig.PlanFromRenderedFiles("node-cp", []kubeadmconfig.File{{RenderPath: "/etc/katl/kubeadm/node-cp/config.yaml", Content: []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n")}})
	if err != nil {
		t.Fatal(err)
	}
	plan.NodeLocalKubelet, plan.SharedKubeletBase = true, true
	node := manifestWithKubeadm().Node
	node.Kubernetes.Kubeadm.ConfigRef = "node-cp"
	input, err := kubeadmconfig.ForNode(plan, node)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGenerationKubeadmConfig(root, "gen0", input); err != nil {
		t.Fatal(err)
	}
	read := func() (kubeadmconfig.Plan, error) {
		files, err := readGenerationKubeadmFiles(root, "gen0", "node-cp")
		if err != nil {
			return kubeadmconfig.Plan{}, err
		}
		got, err := kubeadmconfig.ReadNodeInput("node-cp", files, node)
		return got.Plan(), err
	}
	got, err := read()
	if err != nil || !got.NodeLocalKubelet || !got.SharedKubeletBase || len(got.Patches) != 0 {
		t.Fatalf("owned input = %#v, %v", got, err)
	}
	path := filepath.Join(root, "var/lib/katl/generations/gen0/kubeadm-input/node-cp/katl-input.json")
	if err := os.WriteFile(path, []byte(`{"sharedKubeletBase":"yes"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err == nil {
		t.Fatal("malformed ownership metadata accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	got, err = read()
	if err != nil || got.SharedKubeletBase {
		t.Fatalf("legacy input gained shared-base proof: %#v, %v", got, err)
	}
}

// Kubeadm input may carry bootstrap tokens or certificate keys, so the stored
// copy must be readable by root only. An implementation that keeps the plan's
// 0644 file mode or the persisted-record 0755 directories fails this.
func TestGenerationKubeadmInputIsPrivateToRoot(t *testing.T) {
	root := t.TempDir()
	config := []byte("apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\nbootstrapTokens:\n- token: abcdef.0123456789abcdef\n")
	patch := []byte("spec:\n  containers: []\n")
	plan, err := kubeadmconfig.PlanFromRenderedFiles("control-plane", []kubeadmconfig.File{
		{RenderPath: "/etc/katl/kubeadm/control-plane/config.yaml", Content: config},
		{RenderPath: "/etc/katl/kubeadm/control-plane/patches/kube-apiserver+json.yaml", Content: patch},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteGenerationKubeadmConfig(root, "gen0", nodeInput(t, plan)); err != nil {
		t.Fatal(err)
	}

	base := filepath.Join(root, "var/lib/katl/generations/gen0", generationKubeadmInputDir)
	files := 0
	err = filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		want := os.FileMode(0o600)
		if entry.IsDir() {
			want = 0o700
		} else {
			files++
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %04o, want %04o", path, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files != 2 {
		t.Fatalf("stored kubeadm input files = %d, want config and patch", files)
	}
}
