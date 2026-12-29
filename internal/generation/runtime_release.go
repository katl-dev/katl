package generation

import "github.com/katl-dev/katl/internal/releaseversion"

// FirstEncryptedStateRelease is the first KatlOS release whose runtime unlocks
// an encrypted state partition.
var FirstEncryptedStateRelease = releaseversion.Version{Year: 2026, Month: 12, Patch: 2}

// UnlocksEncryptedState reports whether a runtime can mount an encrypted state
// partition. An older one would fail to boot with /var still locked.
func UnlocksEncryptedState(runtimeVersion string) bool {
	return releaseAtLeast(runtimeVersion, FirstEncryptedStateRelease)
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
