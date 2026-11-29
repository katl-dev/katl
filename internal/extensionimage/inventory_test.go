package extensionimage

import (
	"reflect"
	"testing"

	"github.com/katl-dev/katl/internal/pathinventory"
)

func TestInventory(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		want    pathinventory.Inventory
	}{
		{"e0demo", pathinventory.Inventory{
			"usr":                         {Type: "directory"},
			"usr/bin":                     {Type: "directory"},
			"usr/bin/e0demo":              {Type: "file"},
			"usr/lib":                     {Type: "directory"},
			"usr/lib/e0demo":              {Type: "directory"},
			"usr/lib/e0demo/hello":        {Type: "symlink", Target: "../../share/e0demo/hello.txt"},
			"usr/lib/extension-release.d": {Type: "directory"},
			"usr/lib/extension-release.d/extension-release.e0demo": {Type: "file"},
			"usr/share":                    {Type: "directory"},
			"usr/share/e0demo":             {Type: "directory"},
			"usr/share/e0demo/hello.txt":   {Type: "file"},
			"usr/share/e0demo/numbers.txt": {Type: "file"},
		}},
		{"hardlink", pathinventory.Inventory{
			"d":   {Type: "directory"},
			"d/a": {Type: "file"},
			"d/b": {Type: "file"},
			"d/c": {Type: "file"},
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			img, err := open(fixture(t, tc.fixture), DefaultLimits())
			if err != nil {
				t.Fatalf("Open() = %v", err)
			}

			got, err := img.Inventory()
			if err != nil {
				t.Fatalf("Inventory() = %v", err)
			}

			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Inventory() = %v, want %v", got, tc.want)
			}
		})
	}
}
