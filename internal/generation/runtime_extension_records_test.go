package generation

import (
	"reflect"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionprovenance"
)

func TestRuntimeExtensionRecords(t *testing.T) {
	entry := func(uninventoried string) ExtensionEntry {
		return ExtensionEntry{Record: extensionfacts.Record{Images: []extensionfacts.Image{{Uninventoried: uninventoried}}}}
	}
	admissions := []extensionprovenance.Record{{Repository: "registry.example/katl/extensions/demo"}}
	complete := []ExtensionEntry{entry("")}
	mixed := []ExtensionEntry{entry(""), entry("unsupported")}
	for _, test := range []struct {
		name    string
		records ExtensionRecords
		reads   bool
		want    ExtensionRecords
	}{
		{name: "older runtime, readable records", records: ExtensionRecords{Extensions: complete, Admissions: admissions}, want: ExtensionRecords{Extensions: complete, Admissions: admissions}},
		{name: "declaring runtime", records: ExtensionRecords{Extensions: mixed, Admissions: admissions}, reads: true, want: ExtensionRecords{Extensions: mixed, Admissions: admissions}},
		{name: "older runtime drops every entry", records: ExtensionRecords{Extensions: mixed, Admissions: admissions}, want: ExtensionRecords{Admissions: admissions}},
		{name: "older runtime without admissions", records: ExtensionRecords{Extensions: mixed}, want: ExtensionRecords{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := RuntimeExtensionRecords(test.records, test.reads); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("RuntimeExtensionRecords() = %+v, want %+v", got, test.want)
			}
		})
	}
}
