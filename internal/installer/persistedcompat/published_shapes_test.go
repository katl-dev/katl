package persistedcompat_test

import (
	"encoding"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// publishedRelease is the release whose record shapes are frozen. It decodes
// these records strictly, so one field more makes a record unreadable to a
// node rolled back to it.
const publishedRelease = "v2026.12.2"

// New information goes in a new file that release never opens, not in a
// changed expectation: the files under testdata/shapes were generated from its
// tag.
func TestPublishedRecordShapesAreFrozen(t *testing.T) {
	for name, record := range map[string]any{
		"envelope":                     persistedrecord.Envelope{},
		"katl.install.status":          installstatus.Record{},
		"katl.operation.record":        operation.Snapshot{},
		"katl.operation.journal-event": operation.JournalEvent{},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "testdata", "shapes", publishedRelease, name+".txt"))
			if err != nil {
				t.Fatal(err)
			}
			published := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			current := jsonShape("", reflect.TypeOf(record))
			for _, field := range current {
				if !slices.Contains(published, field) {
					t.Errorf("%s cannot decode %q", publishedRelease, field)
				}
			}
			for _, field := range published {
				if !slices.Contains(current, field) {
					t.Errorf("%s expects %q, which is no longer written", publishedRelease, field)
				}
			}
		})
	}
}

// jsonShape lists every value t can hold in JSON, one "path kind" per line.
func jsonShape(path string, t reflect.Type) []string {
	marshals := func(i reflect.Type) bool { return t.Implements(i) || reflect.PointerTo(t).Implements(i) }
	if t.Kind() == reflect.Pointer {
		return jsonShape(path, t.Elem())
	}
	// The standard library names its raw value differently between releases.
	if t == reflect.TypeFor[json.RawMessage]() {
		return []string{path + " raw"}
	}
	if marshals(reflect.TypeFor[json.Marshaler]()) || marshals(reflect.TypeFor[encoding.TextMarshaler]()) {
		return []string{path + " " + t.String()}
	}
	switch t.Kind() {
	case reflect.Struct:
		var fields []string
		for i := range t.NumField() {
			field := t.Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			switch {
			case name == "-" || !field.IsExported() && !field.Anonymous:
			case name == "" && field.Anonymous:
				fields = append(fields, jsonShape(path, field.Type)...)
			case name == "":
				fields = append(fields, jsonShape(path+"."+field.Name, field.Type)...)
			default:
				fields = append(fields, jsonShape(path+"."+name, field.Type)...)
			}
		}
		return fields
	case reflect.Slice, reflect.Array:
		return jsonShape(path+"[]", t.Elem())
	case reflect.Map:
		return jsonShape(path+"{}", t.Elem())
	default:
		return []string{path + " " + t.Kind().String()}
	}
}
