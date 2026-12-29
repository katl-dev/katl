package agent

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"github.com/katl-dev/katl/internal/systemdisk"
)

type stateVolumeReader func() (systemdisk.StateVolume, error)

// encryptedStateStrands reports whether booting runtimeVersion would leave
// this node's state locked. It reads the running volume only for a runtime
// that cannot unlock one.
func encryptedStateStrands(read stateVolumeReader, root, runtimeVersion string) (bool, error) {
	if generation.UnlocksEncryptedState(runtimeVersion) {
		return false, nil
	}
	if read == nil {
		read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(root) }
	}
	volume, err := read()
	if err != nil {
		return false, fmt.Errorf("check whether state is encrypted, which KatlOS %s cannot unlock: %w", runtimeVersion, err)
	}
	return volume.Encrypted(), nil
}

// refuseLockedState refuses to select a generation whose runtime cannot unlock
// this node's state partition.
func refuseLockedState(read stateVolumeReader, root, generationID string) error {
	spec, _, err := generation.ReadGeneration(root, generationID)
	if err != nil {
		return err
	}
	strands, err := encryptedStateStrands(read, root, spec.Root.RuntimeVersion)
	if err != nil || !strands {
		return err
	}
	return fmt.Errorf("generation %s runs KatlOS %s, which cannot unlock this node's encrypted state partition; select a generation of KatlOS %s or later", generationID, spec.Root.RuntimeVersion, generation.FirstEncryptedStateRelease)
}

// stateEncryptionStatus adds the enrolled credential types to what boot health
// observed. A header that cannot be listed leaves them out and says why.
func stateEncryptionStatus(ctx context.Context, observed *boothealth.StateEncryption, run ToolRunner) *agentapi.EncryptionStatus {
	if observed == nil {
		return nil
	}
	status := &agentapi.EncryptionStatus{
		RequestedType: observed.Requested,
		ActualType:    observed.Actual,
		LuksUuid:      observed.LUKSUUID,
		Diagnostic:    observed.Diagnostic,
	}
	if observed.LUKSUUID == "" {
		return status
	}
	status.State = "unlocked"
	if run == nil {
		run = runChildProcess
	}
	types, err := credentialTypes(ctx, observed.Device, run)
	if err != nil {
		status.Diagnostic = err.Error()
		return status
	}
	status.CredentialTypes = types
	return status
}

// credentialTypes lists the types of the credentials enrolled on device.
func credentialTypes(ctx context.Context, device string, run ToolRunner) ([]string, error) {
	// With no action, systemd-cryptenroll lists the enrolled key slots.
	result := run(ctx, []string{"systemd-cryptenroll", device}, nil)
	if result.Err != nil || result.ExitStatus != 0 {
		return nil, errors.New("cannot list the enrolled credentials with systemd-cryptenroll")
	}
	return enrolledSlotTypes(string(result.Stdout)), nil
}

// enrolledSlotTypes reads the type column of systemd-cryptenroll's slot table.
func enrolledSlotTypes(table string) []string {
	var types []string
	for _, line := range strings.Split(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if _, err := strconv.Atoi(fields[0]); err == nil {
			types = append(types, fields[1])
		}
	}
	return types
}
