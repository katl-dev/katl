package installer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/workstationtest"
)

const (
	encryptedStateRequest  = `{"encryption": {"type": "luks2", "unlock": {"tpm2": {}}}}`
	encryptedVolumeRequest = `[{"name": "vault", "selector": {"disk": {"serial": "vault"}}, "filesystem": "xfs", "encryption": {"type": "luks2", "unlock": {"tpm2": {}}}}]`
)

func TestInstallRuntimeCapabilities(t *testing.T) {
	const released, facts = "usr/lib/katl/configuration-capabilities-v1", "usr/lib/katl/target-facts.json"
	sharedBase := map[string]string{released: "shared-kubelet-base-v1\n"}
	encryption := map[string]string{facts: `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`}
	for _, media := range []bool{false, true} {
		for _, test := range []struct {
			name  string
			holds map[string]string
			// marked and legacy are the selected kubeadm configuration.
			marked, legacy, noKubeadm bool
			// state and volumes are the requested encryption.
			state, volumes string
			refused        string
		}{
			{name: "shared base declared by a released runtime", holds: sharedBase, marked: true},
			{name: "shared base not declared", marked: true, refused: "shared-kubelet-base-v1"},
			{name: "shared base not needed", legacy: true},
			{name: "no kubeadm", noKubeadm: true},
			{name: "encrypted state", holds: encryption, noKubeadm: true, state: encryptedStateRequest},
			{name: "encrypted volume", holds: encryption, noKubeadm: true, volumes: encryptedVolumeRequest},
			{name: "encrypted state without support", holds: sharedBase, noKubeadm: true, state: encryptedStateRequest, refused: "storage-encryption-v1"},
			{name: "encrypted volume without support", holds: sharedBase, noKubeadm: true, volumes: encryptedVolumeRequest, refused: "storage-encryption-v1"},
		} {
			t.Run(test.name+map[bool]string{false: "/explicit", true: "/media"}[media], func(t *testing.T) {
				payload := runtimeCapabilityFixture(t, test.holds)
				commands := &NoopCommandRunner{}
				store := &MemoryStateStore{}
				path := runtimeCapabilityManifest(t, media, !test.noKubeadm, test.state, test.volumes)
				resolver := &recordingKatlosResolver{payload: payload}
				install := &Context{ManifestPath: path, Commands: commands, Store: store, KatlosResolver: resolver, KubeadmConfigs: kubeadmPlans()}
				if media {
					install.DefaultKatlosImage = manifest.KatlosImage{LocalRef: "images/katlos-install.squashfs", SHA256: strings.Repeat("b", 64), SizeBytes: 4096, Version: "2026.7.0", Architecture: "x86_64", RuntimeInterface: "katl-runtime-1", Role: "install"}
					install.MediaKatlosResolver = resolver
					install.KatlosResolver = &recordingKatlosResolver{err: errString("explicit resolver used for media default")}
				}
				selected := install.KubeadmConfigs["control-plane"]
				selected.SharedKubeletBase = test.marked
				selected.NodeLocalKubelet = test.marked || test.legacy
				install.KubeadmConfigs["control-plane"] = selected
				unused := selected
				unused.SharedKubeletBase = true
				install.KubeadmConfigs["unused"] = unused

				err := NewRunner(Plan{loadManifestStep{}, verifyKatlosImageStep{}, stubStep{id: PlanInstall}, stubStep{id: PrepareDisk}}, install).Run(context.Background())
				if test.refused == "" {
					if err != nil || !slices.Contains(install.Completed, PrepareDisk) {
						t.Fatalf("supported installation stopped: %v, completed=%v", err, install.Completed)
					}
				} else {
					if err == nil || !strings.Contains(err.Error(), "does not declare capability "+test.refused+", needed because") || !strings.Contains(err.Error(), "katlctl install apply") {
						t.Fatalf("unsupported runtime error = %v", err)
					}
					if slices.Contains(install.Completed, PlanInstall) || slices.Contains(install.Completed, PrepareDisk) {
						t.Fatalf("unsupported runtime reached disk planning: %v", install.Completed)
					}
					status := store.Statuses[len(store.Statuses)-1]
					if status.State != installstatus.StateFailedBeforeMutation || status.DestructiveMutation {
						t.Fatalf("unsupported runtime status = %+v", status)
					}
				}
				if len(commands.Calls) != 0 {
					t.Fatalf("unexpected host mutations: %v", commands.Calls)
				}
			})
		}
	}
}

func TestInstallRuntimeCapabilitiesNeedEvidence(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		install := &Context{ManifestPath: runtimeCapabilityManifest(t, false, true, "", ""), Commands: &NoopCommandRunner{}, Store: &MemoryStateStore{}, KubeadmConfigs: kubeadmPlans()}
		selected := install.KubeadmConfigs["control-plane"]
		selected.SharedKubeletBase = true
		install.KubeadmConfigs["control-plane"] = selected
		if resolved {
			install.KatlosResolver = &recordingKatlosResolver{}
		}
		err := NewRunner(Plan{loadManifestStep{}, verifyKatlosImageStep{}, stubStep{id: PrepareDisk}}, install).Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "katlctl install apply") || slices.Contains(install.Completed, PrepareDisk) {
			t.Fatalf("resolved=%v error=%v completed=%v", resolved, err, install.Completed)
		}
	}
}

// runtimeCapabilityManifest writes an install manifest requesting state
// encryption and data volumes, which without an image relies on the installer
// media's.
func runtimeCapabilityManifest(t *testing.T, media, kubeadm bool, state, volumes string) string {
	t.Helper()
	node := ""
	if kubeadm {
		node = `, "kubernetes": {"kubeadm": {"configRef": "control-plane"}}`
	}
	path := writeManifestWithNode(t, node)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if media {
		delete(document, "katlosImage")
	}
	install := document["install"].(map[string]any)
	if state != "" {
		install["state"] = json.RawMessage(state)
	}
	if volumes != "" {
		install["volumes"] = json.RawMessage(volumes)
	}
	data, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runtimeCapabilityFixture(t *testing.T, holds map[string]string) katlosimage.Payload {
	t.Helper()
	image := workstationtest.SquashFS(t, holds)
	return katlosimage.Payload{Root: filepath.Dir(image), Runtime: katlosimage.Component{Path: filepath.Base(image)}}
}
