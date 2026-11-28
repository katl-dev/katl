package extensionrecord

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestRecordOwnership(t *testing.T) {
	root := os.DirFS("../..")
	// Static paths and prefix checks are independent of dynamically naming a record.
	recordPath := regexp.MustCompile("extension-release\\.[^\"\\x60\\n]*(%[a-zA-Z]|[\"\\x60]\\s*\\+)|\\+\\s*[\"\\x60][^\"\\x60\\n]*extension-release\\.")
	recordArchitecture := regexp.MustCompile(`"x86-64"|case "aarch64":\s*(return |[^\n]*=\s*)"arm64"`)
	err := fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != "." {
			if name := entry.Name(); name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || path == "internal/extensionrecord" {
				return fs.SkipDir
			}
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		if recordPath.Match(data) {
			t.Errorf("%s constructs an extension release path outside extensionrecord", path)
		}
		if recordArchitecture.Match(data) {
			t.Errorf("%s spells a systemd release architecture outside extensionrecord", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
