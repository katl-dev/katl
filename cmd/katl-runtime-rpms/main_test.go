package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeInventory(t *testing.T) {
	sources := map[string]source{"containerd": {Version: "v2.3.7"}, "crun": {Version: "1.30.1"}}
	for _, tc := range []struct {
		name, inventory string
		valid           bool
	}{
		{"katl packages", "containerd\t0:2.3.7-1.katl.fc44.x86_64\ncrun\t0:1.30.1-1.katl.fc44.x86_64\n", true},
		{"Fedora containerd", "containerd\t0:2.3.7-1.fc44.x86_64\ncrun\t0:1.30.1-1.katl.fc44.x86_64\n", false},
		{"old crun", "containerd\t0:2.3.7-1.katl.fc44.x86_64\ncrun\t0:1.28-1.katl.fc44.x86_64\n", false},
		{"missing crun", "containerd\t0:2.3.7-1.katl.fc44.x86_64\n", false},
		{"duplicate crun", "containerd\t0:2.3.7-1.katl.fc44.x86_64\ncrun\t0:1.30.1-1.katl.fc44.x86_64\ncrun\t0:1.30.1-1.katl.fc44.x86_64\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "packages.tsv")
			if err := os.WriteFile(path, []byte(tc.inventory), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := verifyInventory(path, sources, "44"); (err == nil) != tc.valid {
				t.Fatalf("verifyInventory = %v; valid = %v", err, tc.valid)
			}
		})
	}
}

func TestSourcePins(t *testing.T) {
	for _, version := range []string{"1.30", "1.30.1"} {
		t.Run(version, func(t *testing.T) {
			data, err := json.Marshal(source{Version: version, SHA256: strings.Repeat("a", 64)})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "source.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readSource(path, "crun"); err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, tc := range []struct {
		name, pkg string
		source    source
	}{
		{"missing commit", "containerd", source{Version: "v2.3.7", GoVersion: "1.26.9"}},
		{"missing toolchain", "containerd", source{Version: "v2.3.7", Revision: strings.Repeat("a", 40)}},
		{"missing checksum", "crun", source{Version: "1.30.1"}},
		{"incomplete containerd version", "containerd", source{Version: "v2.3", Revision: strings.Repeat("a", 40), GoVersion: "1.26.9"}},
		{"crun prerelease", "crun", source{Version: "1.31-rc.1", SHA256: strings.Repeat("a", 64)}},
		{"release candidate", "crun", source{Version: "1.31.0-rc.1", SHA256: strings.Repeat("a", 64)}},
		{"RPM macro", "crun", source{Version: "%{lua:os.execute('false')}", SHA256: strings.Repeat("a", 64)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "source.json")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := readSource(path, tc.pkg); err == nil {
				t.Fatal("accepted an invalid source pin")
			}
		})
	}
}

func TestRPMCacheIntegrity(t *testing.T) {
	directory := t.TempDir()
	record := buildRecord{Identity: "builder-and-recipe", Packages: map[string]string{
		"containerd.rpm": "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
		"crun.rpm":       "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	}}
	for name := range record.Packages {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "build.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !validCache(directory, record.Identity) {
		t.Fatal("rejected intact cached RPMs")
	}
	if validCache(directory, "different-builder") {
		t.Fatal("accepted RPMs from a different build")
	}
	if err := os.WriteFile(filepath.Join(directory, "crun.rpm"), []byte("abd"), 0o600); err != nil {
		t.Fatal(err)
	}
	if validCache(directory, record.Identity) {
		t.Fatal("accepted a corrupted cached RPM")
	}
}

func TestPublishRPMsStableTimes(t *testing.T) {
	set := t.TempDir()
	record := buildRecord{Packages: map[string]string{"containerd.rpm": "", "crun.rpm": ""}}
	for name := range record.Packages {
		if err := os.WriteFile(filepath.Join(set, name), []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	first, second := t.TempDir(), t.TempDir()
	if err := publishRPMs(set, first, record); err != nil {
		t.Fatal(err)
	}
	// Distinct copies of identical RPMs must be indistinguishable to mkosi's
	// cache manifest, which records modification times.
	time.Sleep(10 * time.Millisecond)
	if err := publishRPMs(set, second, record); err != nil {
		t.Fatal(err)
	}

	for name := range record.Packages {
		a, err := os.Stat(filepath.Join(first, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(filepath.Join(second, name))
		if err != nil {
			t.Fatal(err)
		}
		if !a.ModTime().Equal(b.ModTime()) {
			t.Errorf("%s modification time differs between copies: %v vs %v", name, a.ModTime(), b.ModTime())
		}
	}
}

// A spec, Go toolchain or revision change at one upstream version rebuilds an
// RPM under the same file name, and mkosi's cache manifest must tell it apart.
func TestPublishRPMsChangedBuildTimes(t *testing.T) {
	published := func(content string) time.Time {
		set := t.TempDir()
		if err := os.WriteFile(filepath.Join(set, "containerd.rpm"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		destination := t.TempDir()
		if err := publishRPMs(set, destination, buildRecord{Packages: map[string]string{"containerd.rpm": ""}}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(destination, "containerd.rpm"))
		if err != nil {
			t.Fatal(err)
		}
		return info.ModTime()
	}
	if published("go1.26.8").Equal(published("go1.26.9")) {
		t.Error("a rebuilt RPM carries the modification time of the one it replaces")
	}
}

func TestGitFetchTransience(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		want   bool
	}{
		"rate limit":    {"fatal: unable to access 'https://github.com/containerd/containerd.git/': The requested URL returned error: 403", true},
		"server error":  {"fatal: unable to access 'x': The requested URL returned error: 503", true},
		"dns":           {"fatal: unable to access 'x': Could not resolve host: github.com", true},
		"stalled":       {"fatal: unable to access 'x': Operation too slow. Less than 1 bytes/sec transferred", true},
		"missing tag":   {"fatal: couldn't find remote ref refs/tags/v9", false},
		"not found":     {"fatal: unable to access 'x': The requested URL returned error: 404", false},
		"unauthorized":  {"fatal: unable to access 'x': The requested URL returned error: 401", false},
		"local failure": {"fatal: not a git repository", false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := (&gitError{err: errors.New("exit status 128"), stderr: tc.stderr}).transient(); got != tc.want {
				t.Fatalf("transient = %v, want %v", got, tc.want)
			}
		})
	}
}
