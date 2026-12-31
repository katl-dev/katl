package extensionbuild

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/extensionrecord"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// recipeTemplate and unitTemplate hold the defaults New fills in. EXTENSION
// stands for the extension's name and PREFIX for its private prefix.
const (
	recipeTemplate = `apiVersion: ` + APIVersion + `
kind: ` + Kind + `
name: EXTENSION
abi: ` + systemextensionbundle.ABI + `
install:
  - from: main
    path: EXTENSION-${version}-linux-${arch}/EXTENSION
    to: PREFIX/bin/EXTENSION
versions:
  # renovate: datasource=github-releases packageName=OWNER/REPOSITORY depName=EXTENSION
  - version: "1.0.0"
    revision: 1
    sources:
      main:
        url: https://github.com/OWNER/REPOSITORY/releases/download/v${version}/EXTENSION-${version}-linux-${arch}.tar.gz
        sha256: ""
`
	unitTemplate = `[Unit]
Description=EXTENSION

[Service]
ExecStart=PREFIX/bin/EXTENSION
DynamicUser=yes
`
)

// New writes a recipe, a unit skeleton and a command entry for a new extension
// into directory, and returns the files it created. It refuses to overwrite a
// recipe.
func New(directory, name string) ([]string, error) {
	if err := systemextensionbundle.ValidateID(name); err != nil {
		return nil, err
	}
	prefix := "/" + extensionrecord.Prefix(name)
	// The command entry is the link from /usr/bin to the program.
	command := filepath.Join(RootfsDirectory, "usr", "bin", name)
	target, err := filepath.Rel("/usr/bin", filepath.Join(prefix, "bin", name))
	if err != nil {
		return nil, err
	}
	files := []struct{ path, content, link string }{
		{path: RecipeFile, content: recipeTemplate},
		{path: filepath.Join(RootfsDirectory, "usr", "lib", "systemd", "system", name+".service"), content: unitTemplate},
		{path: command, link: target},
	}

	for _, file := range files {
		if _, err := os.Lstat(filepath.Join(directory, file.path)); err == nil {
			return nil, fmt.Errorf("%s already exists; new does not overwrite an extension", filepath.Join(directory, file.path))
		}
	}

	replacer := strings.NewReplacer("EXTENSION", name, "PREFIX", prefix)
	var created []string
	for _, file := range files {
		location := filepath.Join(directory, file.path)
		if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
			return created, err
		}
		if file.link != "" {
			if err := os.Symlink(file.link, location); err != nil {
				return created, err
			}
		} else {
			handle, err := os.OpenFile(location, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return created, err
			}
			_, writeErr := handle.WriteString(replacer.Replace(file.content))
			if err := errors.Join(writeErr, handle.Close()); err != nil {
				return created, err
			}
		}
		created = append(created, location)
	}
	return created, nil
}
