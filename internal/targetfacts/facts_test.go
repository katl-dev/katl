package targetfacts

import (
	"errors"
	"reflect"
	"testing"
)

func TestDecodeSchemaVersion(t *testing.T) {
	const fields = `"architecture":"x86_64","kernel":{"flavour":"standard","release":"6.12.0"}`
	for _, test := range []struct {
		name string
		data string
		// newer is the version a NewerSchemaError reports.
		newer     int
		malformed bool
	}{
		{name: "current", data: `{"schemaVersion":3,` + fields + `}`},
		{name: "earlier", data: `{"schemaVersion":1,` + fields + `}`},
		// A capability kind added later does not change the schema version.
		{name: "current with a capability kind it does not know", data: `{"schemaVersion":3,` + fields + `,"capabilities":{"abi":["katl-extension-1"]}}`},

		{name: "newer", data: `{"schemaVersion":4,` + fields + `}`, newer: 4},
		{name: "newer with an unknown field", data: `{"schemaVersion":4,` + fields + `,"capabilities":{}}`, newer: 4},
		{name: "newer with a changed field", data: `{"schemaVersion":4,"kernel":"6.12.0"}`, newer: 4},
		{name: "newer without required fields", data: `{"schemaVersion":4}`, newer: 4},

		{name: "current with an unknown field", data: `{"schemaVersion":3,` + fields + `,"extra":{}}`, malformed: true},
		{name: "no version", data: `{` + fields + `}`, malformed: true},
		{name: "no version with an unknown field", data: `{` + fields + `,"extra":{}}`, malformed: true},
		{name: "negative version", data: `{"schemaVersion":-1,` + fields + `}`, malformed: true},
		{name: "version of another type", data: `{"schemaVersion":"4",` + fields + `}`, malformed: true},
		{name: "truncated newer", data: `{"schemaVersion":4,`, malformed: true},
		{name: "second value", data: `{"schemaVersion":1,` + fields + `}{}`, malformed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts, err := Decode([]byte(test.data))

			var newer *NewerSchemaError
			switch {
			case test.newer != 0:
				if !errors.As(err, &newer) || newer.Version != test.newer || !reflect.DeepEqual(facts, Facts{}) {
					t.Fatalf("Decode() = %+v, %v; want no facts and schema version %d as newer", facts, err, test.newer)
				}
			case test.malformed:
				if err == nil || errors.As(err, &newer) {
					t.Fatalf("Decode() error = %v, want malformed facts", err)
				}
			default:
				if err != nil || facts.Kernel.Release != "6.12.0" {
					t.Fatalf("Decode() = %+v, %v", facts, err)
				}
			}
		})
	}
}

func TestHasBaseGroupTellsAbsentFromEmpty(t *testing.T) {
	const fields = `"schemaVersion":3,"architecture":"x86_64","kernel":{"flavour":"standard","release":"6.12.0"}`
	for _, test := range []struct {
		name, groups    string
		provided, known bool
	}{
		{name: "no list"},
		{name: "null list", groups: `,"baseGroups":null`},
		{name: "empty list", groups: `,"baseGroups":[]`, known: true},
		{name: "listed group", groups: `,"baseGroups":["netdev"]`, provided: true, known: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts, err := Decode([]byte("{" + fields + test.groups + "}"))
			if err != nil {
				t.Fatal(err)
			}

			provided, known := facts.HasBaseGroup("netdev")

			if provided != test.provided || known != test.known {
				t.Errorf("HasBaseGroup() = %t, %t; want %t, %t", provided, known, test.provided, test.known)
			}
		})
	}
}
