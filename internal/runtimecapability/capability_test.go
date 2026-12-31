package runtimecapability

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/targetfacts"
)

const (
	facts    = "usr/lib/katl/target-facts.json"
	released = "usr/lib/katl/configuration-capabilities-v1"
)

func holds(files map[string]string) func(string) ([]byte, error) {
	return func(member string) ([]byte, error) {
		data, ok := files[member]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(data), nil
	}
}

func stateEncrypted(encrypted bool) Requirement {
	return EncryptedState(func() (bool, error) { return encrypted, nil })
}

func TestCheckRefusalNamesTargetCapabilityReasonAndNextStep(t *testing.T) {
	target := Target{Name: "image 9", NextStep: "choose another", Read: holds(nil)}

	for _, test := range []struct {
		requirement Requirement
		want        string
	}{
		{stateEncrypted(true), "image 9 does not declare capability storage-encryption-v1, needed because the state partition is encrypted; choose another"},
		{EncryptedVolumes(func() ([]string, error) { return []string{"vault"}, nil }), "image 9 does not declare capability storage-encryption-v1, needed because volume vault is encrypted; choose another"},
		{EncryptedVolumes(func() ([]string, error) { return []string{"ceph", "vault"}, nil }), "image 9 does not declare capability storage-encryption-v1, needed because volumes ceph, vault are encrypted; choose another"},
		{SharedKubeletBase(func() (bool, error) { return true, nil }), "image 9 does not declare capability shared-kubelet-base-v1, needed because the kubeadm configuration uses a shared kubelet base; choose another"},
	} {
		if err := Check(target, test.requirement); err == nil || err.Error() != test.want {
			t.Errorf("Check() = %v, want %q", err, test.want)
		}
	}

	// Other surfaces present the parts in their own layout.
	var missing *MissingError
	if err := Check(target, stateEncrypted(true)); !errors.As(err, &missing) || missing.Capability != "storage-encryption-v1" || missing.Reason != "the state partition is encrypted" || missing.NextStep != "choose another" {
		t.Errorf("Check() = %#v, want its parts", err)
	}
}

func TestCheckReadsTheDeclarationOfAnyRelease(t *testing.T) {
	const list = "shared-kubelet-base-v1\n"
	for _, test := range []struct {
		name     string
		files    map[string]string
		declares bool
	}{
		{name: "target facts", files: map[string]string{facts: `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`}, declares: true},
		{name: "newer target facts", files: map[string]string{facts: `{"schemaVersion":7,"kernel":"changed","added":{},"capabilities":{"abi":["x"],"node":["later-v1","storage-encryption-v1"]}}`}, declares: true},
		{name: "declared under another kind", files: map[string]string{facts: `{"schemaVersion":2,"capabilities":{"abi":["storage-encryption-v1"]}}`}},
		{name: "another version of the capability", files: map[string]string{facts: `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v10"]}}`}},
		// Target facts that carry capabilities replace the released list.
		{name: "only in the released list beside current facts", files: map[string]string{facts: `{"schemaVersion":2}`, released: "storage-encryption-v1\n"}},
		{name: "released list", files: map[string]string{released: list + "storage-encryption-v1\n"}, declares: true},
		{name: "released list beside earlier facts", files: map[string]string{facts: `{"schemaVersion":1}`, released: list + "storage-encryption-v1\n"}, declares: true},
		{name: "release without the capability", files: map[string]string{facts: `{"schemaVersion":1}`, released: list}},
		{name: "release without a declaration", files: map[string]string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := Check(Target{Name: "target", Read: holds(test.files)}, stateEncrypted(true))
			if test.declares != (err == nil) {
				t.Fatalf("Check() = %v, want declared = %t", err, test.declares)
			}
			if err != nil && strings.Contains(err.Error(), "could not be read") {
				t.Fatalf("Check() = %v, want a readable declaration", err)
			}
		})
	}
}

// A node that needs nothing keeps working with a target that cannot be read.
func TestCheckWithUnreadableDeclaration(t *testing.T) {
	broken := Target{Name: "target", Read: func(string) ([]byte, error) { return nil, errors.New("slot read failed") }}
	malformed := Target{Name: "target", Read: holds(map[string]string{facts: "{", released: "storage-encryption-v1\n"})}

	for _, target := range []Target{broken, malformed} {
		if err := Check(target, stateEncrypted(false)); err != nil {
			t.Errorf("Check() with nothing needed = %v", err)
		}
		err := Check(target, stateEncrypted(true))
		if err == nil || !strings.Contains(err.Error(), "does not declare capability storage-encryption-v1") || !strings.Contains(err.Error(), "its declaration could not be read") {
			t.Errorf("Check() with encrypted state = %v", err)
		}
	}
}

func TestCheckAsksTheNodeOnlyAboutWhatTheTargetLacks(t *testing.T) {
	probed := errors.New("state volume cannot be read")
	need := EncryptedState(func() (bool, error) { return false, probed })

	declaring := Target{Name: "target", Read: holds(map[string]string{facts: `{"schemaVersion":2,"capabilities":{"node":["storage-encryption-v1"]}}`})}
	if err := Check(declaring, need); err != nil {
		t.Fatalf("Check() of a declaring target = %v", err)
	}
	err := Check(Target{Name: "target", Read: holds(nil)}, need)
	if !errors.Is(err, probed) || !strings.Contains(err.Error(), "storage-encryption-v1") {
		t.Fatalf("Check() = %v, want the probe failure naming the capability", err)
	}
}

// Released installers refuse this file when it holds a name outside their
// grammar, so it stays as they know it. New capabilities go in target facts.
func TestReleasedDeclarationIsFrozen(t *testing.T) {
	data, err := os.ReadFile("../../mkosi.profiles/runtime/mkosi.extra/usr/lib/katl/configuration-capabilities-v1")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "shared-kubelet-base-v1\n" {
		t.Fatalf("released capability list = %q", data)
	}
}

// What a build of this source writes to its runtime has to satisfy what this
// source asks for.
func TestThisRuntimeDeclaresEveryRequirement(t *testing.T) {
	data, err := json.Marshal(targetfacts.Facts{SchemaVersion: 2, Capabilities: targetfacts.DeclaredCapabilities()})
	if err != nil {
		t.Fatal(err)
	}
	err = Check(Target{Name: "this runtime", Read: holds(map[string]string{facts: string(data)})},
		stateEncrypted(true),
		EncryptedVolumes(func() ([]string, error) { return []string{"vault"}, nil }),
		SharedKubeletBase(func() (bool, error) { return true, nil }),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeclares(t *testing.T) {
	for _, test := range []struct {
		name string
		data string
		err  error
		want bool
	}{
		{name: "declared", data: `{"schemaVersion":2,"capabilities":{"node":["a-v1"]}}`, want: true},
		{name: "not declared", data: `{"schemaVersion":2,"capabilities":{"node":["b-v1"]}}`},
		{name: "unreadable", err: errors.New("image is gone")},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := Declares(func(string) ([]byte, error) {
				return []byte(test.data), test.err
			}, "a-v1")

			if got != test.want {
				t.Fatalf("Declares() = %v, want %v", got, test.want)
			}
		})
	}
}
