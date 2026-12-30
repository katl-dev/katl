package main

import (
	"context"
	"fmt"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// checkCapabilities refuses a version that nodes would misjudge. A node decides
// from a runtime's version alone what it can do, so the version of a cut and
// its source have to agree on every capability.
func checkCapabilities(ctx context.Context, r *reader, version releaseversion.Version, commit string) error {
	const owner = "internal/generation/runtime_release.go on main"
	for _, capability := range generation.ReleaseCapabilities {
		_, held, err := r.fileAt(ctx, capability.Source, commit)
		if err != nil {
			return fmt.Errorf("check whether %s can %s: %w", commit, capability.Name, err)
		}

		switch expected := capability.In(version.String()); {
		case expected && !held:
			return fmt.Errorf("nodes would trust KatlOS %s to %s, but %s cannot: it has no %s. Choose a version below %s, or raise that release in %s first",
				version, capability.Name, commit, capability.Source, capability.First, owner)
		case !expected && held:
			return fmt.Errorf("%s can %s, but nodes would refuse KatlOS %s for it. Choose %s or later, or lower that release in %s first",
				commit, capability.Name, version, capability.First, owner)
		}
	}
	return nil
}
