package extensionprovenance_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNodeProgramsExcludeSigstore(t *testing.T) {
	root := filepath.Join("..", "..")
	var programs []string
	// The image build recipes own the inventory of programs shipped to nodes.
	for _, profile := range []string{"installer-image", "runtime", "endpoint-advertiser-sysext"} {
		data, err := os.ReadFile(filepath.Join(root, "mkosi.profiles", profile, "mkosi.build"))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			pkg := strings.TrimSpace(line)
			if strings.HasPrefix(pkg, "./cmd/") && len(strings.Fields(pkg)) == 1 {
				programs = append(programs, pkg)
			}
		}
	}
	slices.Sort(programs)
	programs = slices.Compact(programs)
	for _, required := range []string{"./cmd/katlc", "./cmd/katlos-install"} {
		if !slices.Contains(programs, required) {
			t.Fatalf("could not find %s in mkosi build recipes", required)
		}
	}

	args := append([]string{"list", "-deps", "-buildvcs=false"}, programs...)
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	output, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			t.Fatalf("go list node dependencies: %v\n%s", err, failure.Stderr)
		}
		t.Fatal(err)
	}
	for _, pkg := range strings.Fields(string(output)) {
		if strings.HasPrefix(pkg, "github.com/sigstore/") {
			t.Errorf("node programs depend on %s", pkg)
		}
	}
}
