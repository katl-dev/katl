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

func TestUpgradePairUsesPromotedBundles(t *testing.T) {
	published := map[string]bool{"v1.36.1": true, "v1.36.4": true, "v1.37.3": true, "v1.37.4": true, "v1.38.0": true}
	resolve := func(version string) error {
		if !published[version] {
			return errdef.ErrNotFound
		}
		return nil
	}
	maintained := []string{"v1.38.0", "v1.37.5", "v1.36.4"}

	for _, test := range []struct{ name, target, want string }{
		{"previous patch", "v1.37.4", "v1.37.3"},
		{"skips an unpromoted patch", "v1.37.5", "v1.37.4"},
		{"new minor", "v1.38.0", "v1.37.4"},
	} {
		if got, err := upgradeSource(test.target, maintained, resolve); err != nil || got != test.want {
			t.Errorf("%s: upgradeSource(%s) = %q, %v, want %q", test.name, test.target, got, err, test.want)
		}
	}
	for _, test := range []struct{ name, from, want string }{
		{"next minor", "v1.36.1", "v1.37.4"},
		{"newest minor", "v1.38.0", "v1.38.0"},
	} {
		if got, err := upgradeTarget(test.from, maintained, resolve); err != nil || got != test.want {
			t.Errorf("%s: upgradeTarget(%s) = %q, %v, want %q", test.name, test.from, got, err, test.want)
		}
	}
}
