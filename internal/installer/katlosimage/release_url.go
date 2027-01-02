package katlosimage

import "github.com/katl-dev/katl/internal/flavour"

// ReleaseAssetURL is where the release of version publishes the asset name.
func ReleaseAssetURL(version, name string) string {
	return "https://github.com/katl-dev/katl/releases/download/v" + version + "/" + name
}

// ReleaseURL is where the release of version publishes the upgrade image of one
// architecture and flavour. Its metadata is beside it, with ".json" appended.
func ReleaseURL(version, architecture, kernelFlavour string) string {
	name := "katlos" + flavour.Suffix(kernelFlavour) + "-upgrade-" + version + "-" + architecture + ".squashfs"
	return ReleaseAssetURL(version, name)
}
