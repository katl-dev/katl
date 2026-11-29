package kernelmodule

import (
	"maps"
	"testing"

	"github.com/katl-dev/katl/internal/pathinventory"
)

func TestAuthorizedPaths(t *testing.T) {
	const (
		moduleDir  = "usr/lib/modules/6.12.1"
		drbd       = moduleDir + "/kernel/drivers/block/drbd/drbd.ko.xz"
		zfs        = moduleDir + "/extra/zfs.ko"
		undeclared = moduleDir + "/kernel/drivers/block/nbd.ko.xz"
		relocated  = moduleDir + "/extra/loop.ko"
		added      = moduleDir + "/extra/example.ko"
		release    = "usr/lib/extension-release.d/extension-release." + IndexExtensionName
	)
	directory := pathinventory.Entry{Type: pathinventory.Directory}
	file := pathinventory.Entry{Type: pathinventory.File}
	base := pathinventory.Inventory{
		"usr":                            directory,
		"usr/lib":                        directory,
		"usr/lib/modules":                directory,
		moduleDir:                        directory,
		moduleDir + "/modules.dep":       file,
		moduleDir + "/modules.alias.bin": file,
		drbd:                             file,
		zfs:                              file,
		undeclared:                       file,
		moduleDir + "/kernel/drivers/block/loop.ko.xz": file,
	}
	indexes := pathinventory.Inventory{
		"usr":                            directory,
		"usr/lib":                        directory,
		"usr/lib/modules":                directory,
		moduleDir:                        directory,
		moduleDir + "/modules.dep":       file,
		moduleDir + "/modules.alias.bin": file,
		"usr/lib/extension-release.d":    directory,
		release:                          file,
	}
	contracts := map[string]*Contract{
		"drbd.raw": {Modules: []Module{
			{Name: "drbd", Path: drbd, Replaces: "drbd"},
			{Name: "nbd", Path: undeclared},
		}},
		"storage.raw": {Modules: []Module{
			{Name: "zfs", Path: zfs, Replaces: "zfs"},
			// Replaces a base module that lives at another path.
			{Name: "loop", Path: relocated, Replaces: "loop"},
			{Name: "example", Path: added},
		}},
		"tools.raw": nil,
	}

	got := AuthorizedPaths(contracts, indexes, base)

	want := map[string]string{
		drbd:                             "drbd.raw",
		zfs:                              "storage.raw",
		moduleDir + "/modules.dep":       IndexExtensionName + ".raw",
		moduleDir + "/modules.alias.bin": IndexExtensionName + ".raw",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("authorized paths = %v, want %v", got, want)
	}
}
