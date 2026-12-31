// Package runtimecapability decides whether a runtime can do what a node needs
// of it. internal/targetfacts owns what a release declares; callers own the
// facts about the node and where the runtime is read from.
package runtimecapability

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/targetfacts"
)

// releasedDeclarationPath declares the capabilities of runtimes whose target
// facts predate them. Released installers read it too, so it is frozen.
const releasedDeclarationPath = "usr/lib/katl/configuration-capabilities-v1"

// Target is the runtime a node is to boot.
type Target struct {
	// Name and NextStep complete a refusal: what the runtime is, and what to
	// do when it cannot be used.
	Name     string
	NextStep string
	// Read reads one file of the runtime root. A file the root does not hold
	// is fs.ErrNotExist.
	Read func(member string) ([]byte, error)
}

// Requirement is one capability a node may need.
type Requirement struct {
	Capability string
	// Reason says why the node needs the capability, and is empty when it does
	// not. It is asked only of a runtime that does not declare the capability,
	// so an inspection it has to make cannot fail a capable target.
	Reason func() (string, error)
}

// EncryptedState is needed by a node whose state partition is encrypted. An
// older runtime would fail to boot with /var still locked.
func EncryptedState(encrypted func() (bool, error)) Requirement {
	return Requirement{Capability: targetfacts.StorageEncryptionCapability, Reason: func() (string, error) {
		is, err := encrypted()
		if err != nil || !is {
			return "", err
		}
		return "the state partition is encrypted", nil
	}}
}

// EncryptedVolumes is needed by a node with encrypted data volumes. An older
// runtime would boot and leave them locked.
func EncryptedVolumes(names func() ([]string, error)) Requirement {
	return Requirement{Capability: targetfacts.StorageEncryptionCapability, Reason: func() (string, error) {
		volumes, err := names()
		if err != nil || len(volumes) == 0 {
			return "", err
		}
		if len(volumes) == 1 {
			return "volume " + volumes[0] + " is encrypted", nil
		}
		return "volumes " + strings.Join(volumes, ", ") + " are encrypted", nil
	}}
}

// SharedKubeletBase is needed by a node whose kubeadm configuration renders
// kubelet configuration from a shared base.
func SharedKubeletBase(used func() (bool, error)) Requirement {
	return Requirement{Capability: targetfacts.SharedKubeletBaseCapability, Reason: func() (string, error) {
		is, err := used()
		if err != nil || !is {
			return "", err
		}
		return "the kubeadm configuration uses a shared kubelet base", nil
	}}
}

// MissingError is why a node cannot use a runtime, for every surface that has to
// say so.
type MissingError struct {
	Target     string
	Capability string
	// Reason is what about the node needs the capability.
	Reason   string
	NextStep string
	// ReadError is why the target's declaration could not be read, if it could
	// not.
	ReadError error
}

func (e *MissingError) Error() string {
	message := fmt.Sprintf("%s does not declare capability %s, needed because %s; %s", e.Target, e.Capability, e.Reason, e.NextStep)
	if e.ReadError != nil {
		message += fmt.Sprintf(" (its declaration could not be read: %v)", e.ReadError)
	}
	return message
}

func (e *MissingError) Unwrap() error { return e.ReadError }

// Check returns a MissingError for a target that does not declare a capability
// the node needs. A declaration that cannot be read declares nothing. Any other
// error means the node's need could not be established.
func Check(target Target, requirements ...Requirement) error {
	declared, readErr := declaredBy(target.Read)
	for _, requirement := range requirements {
		if slices.Contains(declared, requirement.Capability) {
			continue
		}
		reason, err := requirement.Reason()
		if err != nil {
			return fmt.Errorf("check whether the node needs capability %s, which %s does not declare: %w", requirement.Capability, target.Name, errors.Join(err, readErr))
		}
		if reason == "" {
			continue
		}
		return &MissingError{Target: target.Name, Capability: requirement.Capability, Reason: reason, NextStep: target.NextStep, ReadError: readErr}
	}
	return nil
}

// Declares reports whether the runtime read by read declares capability, for a
// caller that adapts to the runtime instead of refusing it. A declaration that
// cannot be read declares nothing.
func Declares(read func(string) ([]byte, error), capability string) bool {
	declared, err := declaredBy(read)
	return err == nil && slices.Contains(declared, capability)
}

func declaredBy(read func(string) ([]byte, error)) ([]string, error) {
	data, err := read(targetfacts.RecordPath)
	switch {
	case err == nil:
		declaration, err := targetfacts.DecodeDeclaration(data)
		if err != nil {
			return nil, err
		}
		// Schema version 1 has no capabilities.
		if declaration.SchemaVersion >= 2 {
			return declaration.Capabilities[targetfacts.NodeCapabilities], nil
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	data, err = read(releasedDeclarationPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if name := strings.TrimSpace(line); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}
