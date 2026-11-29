package extensionsdk

import (
	"reflect"
	"strings"
	"testing"
)

// The argv fixture is the SDK's v1 contract: a launcher older or newer than
// the image passes exactly these arguments. A change that breaks a line is a
// new contract version and a new label value, not an edit of the fixture.
func TestParseV1Argv(t *testing.T) {
	for _, tc := range []struct {
		argv string
		want Command
	}{
		{"new gvisor", Command{Verb: "new", Name: "gvisor"}},
		{"pin gvisor 20261102.0", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0"}},
		{"pin gvisor 20261102.0 --reset-revision", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0", ResetRevision: true}},
		{"pin --reset-revision gvisor 20261102.0", Command{Verb: "pin", Name: "gvisor", Version: "20261102.0", ResetRevision: true}},
		{"build gvisor", Command{Verb: "build", Name: "gvisor"}},
		{"build gvisor 20261102.0", Command{Verb: "build", Name: "gvisor", Version: "20261102.0"}},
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

func TestParseRefusesOutsideV1(t *testing.T) {
	for _, argv := range []string{
		"",
		"new",
		"new gvisor 1.0.0",
		"new gvisor --reset-revision",
		"pin gvisor",
		"pin gvisor 1.0.0 extra",
		"build gvisor --reset-revision",
		"build gvisor 1.0.0 extra",
		"build --build-dir=_build gvisor",
		"publish gvisor",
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
