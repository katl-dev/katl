package extensionsdk

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The argv fixture is the SDK's contract: a launcher older or newer than
// the image passes exactly these arguments. A change that breaks a line is a
// new contract version and a new label value, not an edit of the fixture.
func TestParseArgv(t *testing.T) {
	for _, tc := range []struct {
		argv string
		want Command
	}{
		{"new gvisor", Command{Verb: "new", Name: "gvisor"}},
		{"pin gvisor 20261102.0", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0"}},
		{"pin gvisor 20261102.0 --reset-revision", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0", ResetRevision: true}},
		{"pin --reset-revision gvisor 20261102.0", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0", ResetRevision: true}},
		{"fetch gvisor", Command{Verb: "fetch", Name: "gvisor"}},
		{"stage gvisor", Command{Verb: "stage", Name: "gvisor"}},
		{"stage gvisor 20261102.0", Command{Verb: "stage", Name: "gvisor", Version: "20261102.0"}},
		{"compile gvisor", Command{Verb: "compile", Name: "gvisor"}},
		{"compile gvisor 20261102.0", Command{Verb: "compile", Name: "gvisor", Version: "20261102.0"}},
		{"build gvisor", Command{Verb: "build", Name: "gvisor"}},
		{"build gvisor 20261102.0", Command{Verb: "build", Name: "gvisor", Version: "20261102.0"}},
		{"build gvisor --sdk ghcr.io/katl-dev/katl/extension-sdk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Command{Verb: "build", Name: "gvisor", SDK: Repository + "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},
		{"test gvisor", Command{Verb: "test", Name: "gvisor"}},
		{"test gvisor 20261102.0", Command{Verb: "test", Name: "gvisor", Version: "20261102.0"}},
		{"test gvisor --output json", Command{Verb: "test", Name: "gvisor", Output: "json"}},
		{"test --output json gvisor 20261102.0", Command{Verb: "test", Name: "gvisor", Version: "20261102.0", Output: "json"}},
	} {
		t.Run(tc.argv, func(t *testing.T) {
			got, err := Parse(strings.Fields(tc.argv))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("Parse = %+v, want %+v", got, tc.want)
			}
			again, err := Parse(got.Args())
			if err != nil || again != got {
				t.Errorf("Parse(Args()) = %+v, %v; want %+v", again, err, got)
			}
		})
	}
}

func TestParseRefusesOutsideContract(t *testing.T) {
	for _, argv := range []string{
		"",
		"new",
		"new gvisor 1.0.0",
		"new gvisor --reset-revision",
		"pin gvisor",
		"pin gvisor 1.0.0 extra",
		"build gvisor --reset-revision",
		"fetch gvisor --output json",
		"fetch gvisor 20261102.0",
		"compile gvisor 1.0.0 extra",
		"build gvisor 1.0.0 extra",
		"build --build-dir=_build gvisor",
		"publish gvisor",
		"test",
		"test gvisor --output",
		"test gvisor --output yaml",
		"test gvisor --reset-revision",
		"test gvisor --target x",
		"test gvisor 1.0.0 extra",
		"new gvisor --output json",
		"pin gvisor 1.0.0 --output json",
		"build gvisor --output json",
		"build gvisor --sdk",
		"build gvisor --sdk ghcr.io/katl-dev/katl/extension-sdk:2027.1.1",
		"compile gvisor --sdk ghcr.io/katl-dev/katl/extension-sdk@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	} {
		if got, err := Parse(strings.Fields(argv)); err == nil {
			t.Errorf("Parse(%q) = %+v, want an error", argv, got)
		}
	}
}

func TestArgsOrder(t *testing.T) {
	got := Command{Verb: "pin", Name: "a", Version: "1", ResetRevision: true}.Args()
	if want := []string{"pin", "a", "1", "--reset-revision"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Args = %q, want %q", got, want)
	}
}

// A launcher refuses an image whose label differs from ContractVersion, so the
// image definition and the contract it implements must change together.
func TestContainerfileCarriesTheContract(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "Containerfile.extension-sdk"))
	if err != nil {
		t.Fatal(err)
	}
	label := ContractLabel + `="` + ContractVersion + `"`
	if !strings.Contains(string(data), label) {
		t.Errorf("Containerfile.extension-sdk does not carry %s", label)
	}
}
