package systemdunit_test

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/systemdunit"
)

func runtimeUnitNames(t *testing.T) []string {
	t.Helper()
	entries, err := systemdunit.RuntimeUnits.ReadDir("units")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if len(names) == 0 {
		t.Fatal("no runtime units are embedded")
	}
	return names
}

func TestRuntimeUnitsParse(t *testing.T) {
	names := runtimeUnitNames(t)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			data, err := systemdunit.RuntimeUnits.ReadFile("units/" + name)
			if err != nil {
				t.Fatal(err)
			}
			values, err := parseUnit(string(data))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if len(values["Unit.Description"]) == 0 {
				t.Fatal("no [Unit] Description=")
			}

			switch path.Ext(name) {
			case ".service":
				if len(values["Service.ExecStart"]) == 0 {
					t.Fatal("no [Service] ExecStart=")
				}
			case ".timer":
				active, boot := values["Timer.OnActiveSec"], values["Timer.OnBootSec"]
				if len(active)+len(boot) != 1 {
					t.Fatalf("OnActiveSec = %q, OnBootSec = %q, want one schedule", active, boot)
				}
				target := values["Timer.Unit"]
				if len(target) != 1 {
					t.Fatalf("Unit = %q, want one target", target)
				}
				// The boot trial deadline is a single boot-scoped timer.
				if len(boot) == 1 {
					if strings.Contains(name, "@") || strings.Contains(target[0], "@") {
						t.Fatalf("boot-scoped timer %s targets %q, want plain units", name, target)
					}
					return
				}
				// A timer instance activates the same instance of an embedded
				// template, so the target must ship beside it.
				if !strings.Contains(target[0], "@%i.") {
					t.Fatalf("Unit = %q, want one template instance named by %%i", target)
				}
				template := strings.Replace(target[0], "@%i.", "@.", 1)
				if _, err := systemdunit.RuntimeUnits.ReadFile("units/" + template); err != nil {
					t.Fatalf("timer target %s is not embedded: %v", template, err)
				}
			default:
				t.Fatalf("unexpected unit type %q", path.Ext(name))
			}
		})
	}
}

// The runtime image installs these files verbatim; an installed system's state
// tree must receive the same bytes.
func TestGenerationWritesRuntimeUnits(t *testing.T) {
	root := t.TempDir()
	assets, err := generation.WriteState(root, generation.StateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range runtimeUnitNames(t) {
		want, err := systemdunit.RuntimeUnits.ReadFile("units/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(root, "etc/systemd/system", name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("state tree %s differs from the embedded unit (read error %v):\n%s", name, err, got)
		}
		if name == "katl-system-extensions-activate.service" && assets.ExtensionActivate != string(want) {
			t.Errorf("rendered extension activation differs from the embedded unit:\n%s", assets.ExtensionActivate)
		}
	}
}

// parseUnit reads systemd's unit file syntax strictly enough to reject lines
// systemd would ignore with a warning. Values are keyed "Section.Key".
func parseUnit(data string) (map[string][]string, error) {
	values := map[string][]string{}
	section := ""
	lines := strings.Split(data, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		for strings.HasSuffix(line, "\\") && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, "\\") + " " + strings.TrimSpace(lines[i])
		}
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = strings.TrimSuffix(strings.TrimPrefix(line, "["), "]")
			if section == "" || strings.ContainsAny(section, "[] ") {
				return nil, fmt.Errorf("line %d: invalid section %q", i+1, line)
			}
		default:
			key, value, ok := strings.Cut(line, "=")
			key = strings.TrimSpace(key)
			if !ok || key == "" || strings.ContainsAny(key, " \t") {
				return nil, fmt.Errorf("line %d: not an assignment: %q", i+1, line)
			}
			if section == "" {
				return nil, fmt.Errorf("line %d: assignment outside a section: %q", i+1, line)
			}
			values[section+"."+key] = append(values[section+"."+key], strings.TrimSpace(value))
		}
	}
	return values, nil
}

// The recovery network runs only when no generation networkd configuration is
// in effect, and must never become a dependency of the chains whose failure it
// papers over.
func TestRecoveryNetworkUnitOrdering(t *testing.T) {
	data, err := systemdunit.RuntimeUnits.ReadFile("units/katl-recovery-network.service")
	if err != nil {
		t.Fatal(err)
	}
	values, err := parseUnit(string(data))
	if err != nil {
		t.Fatal(err)
	}

	if got := values["Unit.ConditionDirectoryNotEmpty"]; len(got) != 1 || got[0] != "!/etc/systemd/network" {
		t.Errorf("ConditionDirectoryNotEmpty = %q, want !/etc/systemd/network", got)
	}
	words := func(key string) []string {
		var all []string
		for _, value := range values[key] {
			all = append(all, strings.Fields(value)...)
		}
		return all
	}
	if got := words("Unit.After"); !slices.Contains(got, "systemd-confext.service") {
		t.Errorf("After = %q, want systemd-confext.service", got)
	}
	if got := words("Unit.Before"); !slices.Contains(got, "systemd-networkd.service") {
		t.Errorf("Before = %q, want systemd-networkd.service", got)
	}
	for _, key := range []string{"Unit.Requires", "Unit.Requisite", "Unit.BindsTo", "Unit.PartOf", "Unit.Wants"} {
		if got := values[key]; len(got) != 0 {
			t.Errorf("%s = %q, want no dependency", key, got)
		}
	}
}
