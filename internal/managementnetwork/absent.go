package managementnetwork

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/installer/networkdconfig"
)

// AbsentLinks describes the interfaces that required .network units below root
// name and that are not among present, as a misspelled interface name leaves
// them. networkd never lists such a link, so readiness cannot report it. It
// returns "" when every named unit has a link or the units cannot be read.
func AbsentLinks(root string, present []string) string {
	// An empty list is no observation of the node's interfaces.
	if len(present) == 0 {
		return ""
	}
	files, err := networkFiles(root)
	if err != nil {
		return ""
	}
	var absent []string
	for _, unit := range networkdconfig.RequiredNamedUnits(files) {
		if !slices.ContainsFunc(unit.Names, func(name string) bool { return slices.Contains(present, name) }) {
			absent = append(absent, fmt.Sprintf("%s names interface %s", unit.Unit, strings.Join(unit.Names, " or ")))
		}
	}
	if len(absent) == 0 {
		return ""
	}
	return strings.Join(absent, " and ") + ", which this node does not have"
}

// networkFiles reads the generation's networkd configuration, keyed by node
// path.
func networkFiles(root string) (map[string]string, error) {
	files := map[string]string{}
	dir := filepath.Join(root, filepath.FromSlash(networkdconfig.Directory))
	for _, pattern := range []string{"*.network", "*.network.d/*.conf"} {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			data, err := os.ReadFile(match)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			relative, err := filepath.Rel(dir, match)
			if err != nil {
				return nil, err
			}
			files[path.Join(networkdconfig.Directory, filepath.ToSlash(relative))] = string(data)
		}
	}
	return files, nil
}
