package kernelmodule

import "github.com/katl-dev/katl/internal/pathinventory"

// AuthorizedPaths maps each path that a kernel selection may provide over the
// target's base to the activation file name of the only image that may provide
// it there: declared replacements of base modules, and module indexes composed
// over the base's.
//
// contracts is keyed by the activation file name of the sysext that holds the
// contract's modules, and a nil contract authorizes nothing. indexes inventories
// the composed index layer, or is nil when there is none. Module content and
// declarations are not validated here, so the result holds only for a selection
// that composition accepts.
func AuthorizedPaths(contracts map[string]*Contract, indexes, base pathinventory.Inventory) map[string]string {
	authorized := map[string]string{}
	for image, contract := range contracts {
		if contract == nil {
			continue
		}
		for _, module := range contract.Modules {
			if _, provided := base[module.Path]; provided && module.Replaces != "" {
				authorized[module.Path] = image
			}
		}
	}
	for path, entry := range indexes {
		// A directory is shared with the base, so it needs no authorization.
		if _, provided := base[path]; provided && entry.Type != pathinventory.Directory {
			authorized[path] = IndexExtensionName + ".raw"
		}
	}
	return authorized
}
