package extensionmount

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
)

var payload = map[string]string{
	"usr/lib/systemd/system/kubelet.service":                   "[Service]\n",
	"usr/lib/systemd/system/kubelet.service.d/10-kubeadm.conf": "[Service]\n",
	// A published payload also holds units that the node must not run.
	"usr/lib/systemd/system/ssh.socket":  "[Socket]\n",
	"usr/share/licenses/ethtool/LICENSE": "text\n",
}

func TestActivateMountsTheKubernetesPayload(t *testing.T) {
	root := t.TempDir()
	// The record's activation path is where a merging release links it.
	ref := writeGeneration(t, root, map[string]string{"kubernetes": "katl.system-extension.v1"})["kubernetes"]
	spec, status, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		t.Fatal(err)
	}
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: payload}

	if _, err := generation.ApplyActivation(root, generation.RecordFromSplit(spec, status)); err != nil {
		t.Fatalf("ApplyActivation() error = %v", err)
	}
	if err := Reactivate(t.Context(), root, generationID, commands); err != nil {
		t.Fatalf("Reactivate() error = %v", err)
	}

	if _, err := os.Lstat(filepath.Join(root, ref.ActivationPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the payload is set to merge: %v", err)
	}
	assertPayload(t, root, ref)
	for _, unit := range []string{"kubelet.service", "kubelet.service.d/10-kubeadm.conf"} {
		if _, err := os.Stat(filepath.Join(root, unitDir, unit)); err != nil {
			t.Errorf("unit %s was not provided: %v", unit, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, unitDir, "ssh.socket")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("another payload unit was provided: %v", err)
	}
}

func TestActivateKubernetesReplacesThePayload(t *testing.T) {
	root := t.TempDir()
	booted := writeGeneration(t, root, map[string]string{"kubernetes": "katl.system-extension.v1"})["kubernetes"]
	upgrade := writeImage(t, root, "upgrade").Ref
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: payload}
	if err := Reactivate(t.Context(), root, generationID, commands); err != nil {
		t.Fatalf("Reactivate() error = %v", err)
	}

	if err := ActivateKubernetes(t.Context(), root, upgrade, commands); err != nil {
		t.Fatalf("ActivateKubernetes() error = %v", err)
	}
	// The boot unit can run again; it must not undo the replacement.
	if err := Reactivate(t.Context(), root, generationID, commands); err != nil {
		t.Fatalf("Reactivate() after the replacement error = %v", err)
	}

	assertPayload(t, root, upgrade)
	if _, err := os.Lstat(filepath.Join(root, mountRoot, "kubernetes", booted.SHA256)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the superseded payload is still mounted: %v", err)
	}
	assertImageRecord(t, root, upgrade, true)
	assertImageRecord(t, root, booted, false)

	// Naming a generation puts its payload back.
	if err := Activate(t.Context(), root, generationID, commands); err != nil {
		t.Fatalf("Activate() error = %v", err)
	}
	assertPayload(t, root, booted)
}

func TestMountedKubernetesIsNotSwitchedTo(t *testing.T) {
	root := t.TempDir()
	booted := writeGeneration(t, root, map[string]string{"kubernetes": "katl.system-extension.v1"})["kubernetes"]
	target := writeImage(t, root, "upgrade").Ref
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: payload}
	if err := Reactivate(t.Context(), root, generationID, commands); err != nil {
		t.Fatalf("Reactivate() error = %v", err)
	}

	mount, err := MountKubernetes(t.Context(), root, target, commands)

	if err != nil {
		t.Fatalf("MountKubernetes() error = %v", err)
	}
	assertPayload(t, root, booted)
	// A payload mounted only to run its programs keeps no generation.
	assertImageRecord(t, root, target, false)
	// Releasing the payload the node runs from leaves it in place.
	for _, ref := range []generation.ExtensionRef{booted, target} {
		if err := ReleaseKubernetes(root, ref, commands); err != nil {
			t.Fatalf("ReleaseKubernetes(%s) error = %v", ref.Path, err)
		}
	}
	assertPayload(t, root, booted)
	if _, err := os.Lstat(filepath.Join(root, mount)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the released payload is still mounted: %v", err)
	}
	if _, mounted, err := readMount(root, mount); err != nil || mounted {
		t.Errorf("mount table holds the released payload: %t, %v", mounted, err)
	}
	assertImageRecord(t, root, booted, true)
	assertImageRecord(t, root, target, false)
}

// assertImageRecord checks whether the image of ref is recorded as run from,
// which keeps the generation that holds its file.
func assertImageRecord(t *testing.T, root string, ref generation.ExtensionRef, recorded bool) {
	t.Helper()
	target, err := os.Readlink(filepath.Join(root, generation.MountedImagesDir, "kubernetes", ref.SHA256))
	switch {
	case recorded && (err != nil || target != ref.Path):
		t.Errorf("record of %s = %q, %v", ref.Path, target, err)
	case !recorded && !errors.Is(err, os.ErrNotExist):
		t.Errorf("released image %s is still recorded: %q, %v", ref.Path, target, err)
	}
}

func TestActivateKubernetesRefusesAnotherImage(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "proc/self/mountinfo"), "")
	ref := writeImage(t, root, "payload").Ref
	write(t, filepath.Join(root, ref.Path), "other\n")
	commands := &fakeMounts{t: t, root: root, pending: map[string]string{}, image: payload}

	err := ActivateKubernetes(t.Context(), root, ref, commands)

	if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") || len(commands.mounted) != 0 {
		t.Fatalf("ActivateKubernetes() error = %v, mounted = %v", err, commands.mounted)
	}
}

func TestReplaceLinkNeverRemovesTheLink(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := replaceLink(link, "first"); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(done)
		for _, target := range []string{"second", "first"} {
			for range 500 {
				if err := replaceLink(link, target); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if _, err := os.Readlink(link); err != nil {
			t.Errorf("lookup failed during replacement: %v", err)
			break
		}
	}
	wg.Wait()
}

func assertPayload(t *testing.T, root string, ref generation.ExtensionRef) {
	t.Helper()
	extension := generation.MountedExtension{ID: "kubernetes", Ref: ref}
	if failures := observed(t, root, extension); len(failures) != 0 {
		t.Fatalf("payload %s: %v", ref.Path, failures)
	}
}
