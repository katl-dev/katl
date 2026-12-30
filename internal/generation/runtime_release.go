package generation

import (
	"strings"

	"github.com/katl-dev/katl/internal/releaseversion"
)

// FirstEncryptedStateRelease is the first KatlOS release whose runtime unlocks
// an encrypted state partition. It is above every 2026.12 version so that a
// patch release without the unlock code is never taken for one that has it.
var FirstEncryptedStateRelease = releaseversion.Version{Year: 2027, Month: 1}

// FirstEncryptedVolumeRelease is the first KatlOS release whose runtime
// unlocks encrypted data volumes. It is the release that brings encrypted
// state, unless one is cut with only that.
var FirstEncryptedVolumeRelease = FirstEncryptedStateRelease

// ReleaseCapability is something a runtime can do from the First release on,
// which a node judges from the runtime's version alone.
type ReleaseCapability struct {
	Name  string
	First releaseversion.Version
	// Source is the file that implements the capability. A release is cut as
	// First or later exactly when its source holds this file; katl-release cut
	// refuses otherwise.
	Source string
}

// ReleaseCapabilities is every capability whose releases katl-release checks
// against the source it cuts.
var ReleaseCapabilities = []ReleaseCapability{
	{Name: "unlock encrypted state", First: FirstEncryptedStateRelease, Source: "internal/systemdisk/state.go"},
	{Name: "unlock encrypted data volumes", First: FirstEncryptedVolumeRelease, Source: "internal/katlc/agent/volume_encryption.go"},
}

// In reports whether a runtime of runtimeVersion is taken to have the
// capability.
func (c ReleaseCapability) In(runtimeVersion string) bool {
	return releaseAtLeast(runtimeVersion, c.First)
}

// UnlocksEncryptedState reports whether a runtime can mount an encrypted state
// partition. An older one would fail to boot with /var still locked.
func UnlocksEncryptedState(runtimeVersion string) bool {
	return releaseAtLeast(runtimeVersion, FirstEncryptedStateRelease)
}

// UnlocksEncryptedVolumes reports whether a runtime can mount encrypted data
// volumes. An older one would boot and leave them locked.
func UnlocksEncryptedVolumes(runtimeVersion string) bool {
	return releaseAtLeast(runtimeVersion, FirstEncryptedVolumeRelease)
}

// EncryptedStorage is the encrypted storage a runtime has to unlock for a node
// that boots it.
type EncryptedStorage struct {
	State   bool
	Volumes []string
}

// LockedUnder names what runtimeVersion would leave locked and the first
// release that unlocks it. Both are empty when it unlocks all of storage.
func (s EncryptedStorage) LockedUnder(runtimeVersion string) (what, first string) {
	switch {
	case s.State && !UnlocksEncryptedState(runtimeVersion):
		return "encrypted state partition", FirstEncryptedStateRelease.String()
	case len(s.Volumes) > 0 && !UnlocksEncryptedVolumes(runtimeVersion):
		noun := "encrypted volume "
		if len(s.Volumes) > 1 {
			noun = "encrypted volumes "
		}
		return noun + strings.Join(s.Volumes, ", "), FirstEncryptedVolumeRelease.String()
	}
	return "", ""
}

// releaseAtLeast reports whether a runtime has what first appeared in the
// first release. A final release or an alpha, beta or rc candidate is judged
// by its base; any -dev.N build or version outside the release grammar counts
// as having it. A development stamp does not identify the code a build
// contains: depending on the build path it comes from the calendar month or
// from the release tags reachable on the built branch.
func releaseAtLeast(runtimeVersion string, first releaseversion.Version) bool {
	version, err := releaseversion.Parse(runtimeVersion)
	if err != nil || version.Stage == releaseversion.Dev {
		return true
	}
	return version.Base().Compare(first) >= 0
}
