package main

import (
	"errors"
	"reflect"
	"testing"

	"oras.land/oras-go/v2/errdef"
)

func TestNewestPromoted(t *testing.T) {
	// v1.38.1 and v1.36.9 are upstream releases whose bundles do not exist yet.
	published := map[string]bool{"v1.38.0": true, "v1.37.4": true, "v1.36.7": true}

	got, err := newestPromoted([]string{"v1.39.0", "v1.38.1", "v1.37.4", "v1.36.9"}, func(version string) error {
		if !published[version] {
			return errdef.ErrNotFound
		}
		return nil
	})

	if err != nil {
		t.Fatalf("newestPromoted() error = %v", err)
	}
	want := []releaseMatrixEntry{{PayloadVersion: "v1.38.0"}, {PayloadVersion: "v1.37.4"}, {PayloadVersion: "v1.36.7"}}
	if !reflect.DeepEqual(got.Include, want) {
		t.Fatalf("newestPromoted() = %v, want %v", got.Include, want)
	}
}

func TestNewestPromotedFails(t *testing.T) {
	outage := errors.New("registry unavailable")
	for name, result := range map[string]error{"nothing promoted": errdef.ErrNotFound, "registry error": outage} {
		t.Run(name, func(t *testing.T) {
			got, err := newestPromoted([]string{"v1.38.1"}, func(string) error { return result })
			if err == nil || errors.Is(result, outage) && !errors.Is(err, outage) {
				t.Fatalf("newestPromoted() = %v, %v", got, err)
			}
		})
	}
}
