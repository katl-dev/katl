package generation

import (
	"strings"

	"github.com/katl-dev/katl/internal/releaseversion"
)

// FirstEncryptedStateRelease is the first KatlOS release whose runtime unlocks
// an encrypted state partition.
var FirstEncryptedStateRelease = releaseversion.Version{Year: 2026, Month: 12, Patch: 2}

// FirstEncryptedVolumeRelease is the first KatlOS release whose runtime
// unlocks encrypted data volumes. It is the release that brings encrypted
// state, unless one is cut with only that.
var FirstEncryptedVolumeRelease = FirstEncryptedStateRelease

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
