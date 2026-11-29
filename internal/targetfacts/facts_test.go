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
		{name: "current", data: `{"schemaVersion":1,` + fields + `}`},

		{name: "newer", data: `{"schemaVersion":2,` + fields + `}`, newer: 2},
		{name: "newer with an unknown field", data: `{"schemaVersion":3,` + fields + `,"capabilities":{}}`, newer: 3},
		{name: "newer with a changed field", data: `{"schemaVersion":2,"kernel":"6.12.0"}`, newer: 2},
		{name: "newer without required fields", data: `{"schemaVersion":2}`, newer: 2},

		{name: "current with an unknown field", data: `{"schemaVersion":1,` + fields + `,"capabilities":{}}`, malformed: true},
		{name: "no version", data: `{` + fields + `}`, malformed: true},
		{name: "no version with an unknown field", data: `{` + fields + `,"capabilities":{}}`, malformed: true},
		{name: "negative version", data: `{"schemaVersion":-1,` + fields + `}`, malformed: true},
		{name: "version of another type", data: `{"schemaVersion":"2",` + fields + `}`, malformed: true},
		{name: "truncated newer", data: `{"schemaVersion":2,`, malformed: true},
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
