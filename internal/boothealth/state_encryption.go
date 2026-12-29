package boothealth

import (
	"errors"
	"os"

	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/systemdisk"
)

// StateEncryption compares the encryption the node's configuration requests
// for its state partition with what backs /var.
type StateEncryption struct {
	// Requested and Actual are manifest encryption types, empty when unknown.
	Requested string
	Actual    string
	// Device and LUKSUUID identify an encrypted state partition.
	Device   string
	LUKSUUID string
	// Diagnostic says why Requested or Actual is unknown.
	Diagnostic string
}

// withStateEncryption reports a node whose state partition is not encrypted as
// configured. Actual encryption is never taken from configuration.
func (r Reader) withStateEncryption(health Status) Status {
	observed := &StateEncryption{}
	configured, _, err := configapply.ReadEffectiveGenerationManifest(r.Root, health.SelectedGenerationID)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return health
	case err != nil:
		observed.Diagnostic = "cannot read the requested state encryption: " + err.Error()
	case configured.Install.State.Encrypted():
		observed.Requested = manifest.EncryptionLUKS2
	default:
		observed.Requested = manifest.EncryptionNone
	}
	read := r.ReadStateVolume
	if read == nil {
		read = func() (systemdisk.StateVolume, error) { return systemdisk.MountedStateVolume(r.Root) }
	}
	volume, err := read()
	switch {
	case err != nil:
		observed.Diagnostic = "cannot read what backs /var: " + err.Error()
	case volume.Encrypted():
		observed.Actual, observed.Device, observed.LUKSUUID = manifest.EncryptionLUKS2, volume.Partition.DevicePath(), volume.LUKSUUID
	default:
		observed.Actual = manifest.EncryptionNone
	}
	health.StateEncryption = observed

	var problem string
	switch {
	case observed.Requested == "":
		return health
	case observed.Actual == "":
		// Only a node that asked for encryption is in doubt.
		if observed.Requested != manifest.EncryptionLUKS2 {
			return health
		}
		if health.State == Healthy {
			health.State = Unknown
		}
		problem = "the configuration requests an encrypted state partition and KatlOS " + observed.Diagnostic
	case observed.Actual != observed.Requested:
		if health.State == Healthy {
			health.State, health.Guided = Unhealthy, true
		}
		problem = "the state partition's encryption is " + observed.Actual + " and the configuration requests " + observed.Requested +
			". Encryption is set only at install; reinstall the node with the configuration it should have"
	default:
		return health
	}
	health.Diagnostic = AppendSentence(health.Diagnostic, problem)
	return health
}
