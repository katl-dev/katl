package extensionbuild

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
)

// recipeTemplate and unitTemplate hold the defaults New fills in. EXTENSION
// stands for the extension's name.
const (
	recipeTemplate = `apiVersion: ` + APIVersion + `
kind: ` + Kind + `
name: EXTENSION
abi: ` + systemextensionbundle.ABI + `
install:
  - from: main
    path: EXTENSION-${version}-linux-${arch}/EXTENSION
    to: /usr/bin/EXTENSION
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
ExecStart=/usr/bin/EXTENSION
DynamicUser=yes
`
)

// New writes a recipe and a unit skeleton for a new extension into directory,
// and returns the files it created. It refuses to overwrite a recipe.
func New(directory, name string) ([]string, error) {
	if err := systemextensionbundle.ValidateID(name); err != nil {
		return nil, err
	}
	files := []struct{ path, content string }{
		{RecipeFile, recipeTemplate},
		{filepath.Join(RootfsDirectory, "usr", "lib", "systemd", "system", name+".service"), unitTemplate},
	}

	for _, file := range files {
		if _, err := os.Lstat(filepath.Join(directory, file.path)); err == nil {
			return nil, fmt.Errorf("%s already exists; new does not overwrite an extension", filepath.Join(directory, file.path))
		}
	}

	var created []string
	for _, file := range files {
		location := filepath.Join(directory, file.path)
		if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
			return created, err
		}
		handle, err := os.OpenFile(location, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return created, err
		}
		_, writeErr := handle.WriteString(strings.ReplaceAll(file.content, "EXTENSION", name))
		if err := errors.Join(writeErr, handle.Close()); err != nil {
			return created, err
		}
		created = append(created, location)
	}
	return created, nil
}
