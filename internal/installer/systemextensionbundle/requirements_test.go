package systemextensionbundle

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/targetfacts"
)

func TestEvaluate(t *testing.T) {
	raw, blobs := exampleManifest(t)
	resolved, err := Resolve(t.Context(), exportManifest(t, raw, blobs))
	if err != nil {
		t.Fatal(err)
	}
	requirements := resolved.Bundle.Requires
	for _, test := range []struct {
		name    string
		systemd []string
		config  []string
		shim    []string
		want    string
	}{
		{"exact floor", []string{"262"}, []string{"4"}, []string{"2", "3"}, ""},
		{"different digit count", []string{"1000"}, []string{"4"}, []string{"2", "3"}, ""},
		{"below floor", []string{"261"}, []string{"4"}, []string{"2", "3"}, `interface "systemd" floor "262" is unsatisfied (target advertises ["261"])`},
		{"invalid floor fact", []string{"262.0"}, []string{"4"}, []string{"3"}, `interface "systemd" floor`},
		{"two floor facts", []string{"262", "263"}, []string{"4"}, []string{"3"}, `interface "systemd" floor`},
		{"exact value absent", []string{"262"}, []string{"5"}, []string{"3"}, `interface "containerd.config" exact`},
		{"two exact facts", []string{"262"}, []string{"4", "5"}, []string{"3"}, `interface "containerd.config" exact`},
		{"no shim value", []string{"262"}, []string{"4"}, nil, `interface "containerd.shim" any-of`},
	} {
		t.Run(test.name, func(t *testing.T) {
			facts := Facts{
				ABIVersions: []string{"katl-extension-1"}, PathClasses: []string{"containerd.runtime", "core"},
				Interfaces: map[string][]string{"systemd": test.systemd, "containerd.config": test.config, "containerd.shim": test.shim},
			}
			err := Evaluate(requirements, facts)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("Evaluate = %v, want %q", err, test.want)
			}
		})
	}

	facts := Facts{ABIVersions: []string{"katl-extension-1"}}
	err = Evaluate(requirements, facts)
	if err == nil {
		t.Fatal("accepted missing facts")
	}
	for _, want := range []string{`path-class provided "core"`, `interface "systemd" floor "262"`, `interface "containerd.config" exact ["4"]`, `interface "containerd.shim" any-of ["3"]`} {
		if !strings.Contains(err.Error(), want+" is unsatisfied (target advertises [])") {
			t.Errorf("Evaluate = %v, missing refusal for %s", err, want)
		}
	}
	if err := Evaluate(requirements, Facts{}); err == nil || !strings.Contains(err.Error(), `abi equals "katl-extension-1" is unsatisfied (target advertises [])`) {
		t.Fatalf("Evaluate with zero facts = %v", err)
	}
}

func TestEvaluateShimIntersection(t *testing.T) {
	facts := Facts{Interfaces: map[string][]string{"containerd.shim": {"2", "3"}}}
	requirement := extensionfacts.Requirement{Kind: "interface", Name: "containerd.shim", Comparison: "any-of", Operand: json.RawMessage(`["3"]`)}
	if err := Evaluate([]extensionfacts.Requirement{requirement}, facts); err != nil {
		t.Fatal(err)
	}
	requirement.Operand = json.RawMessage(`["4"]`)
	if err := Evaluate([]extensionfacts.Requirement{requirement}, facts); err == nil {
		t.Fatal("accepted a shim version outside the target's set")
	}
}

func TestEvaluateMeasuredTarget(t *testing.T) {
	requirements := []extensionfacts.Requirement{
		{Kind: "abi", Comparison: "equals", Operand: json.RawMessage(`"katl-extension-1"`)},
		{Kind: "path-class", Comparison: "provided", Operand: json.RawMessage(`"core"`)},
		{Kind: "interface", Name: "systemd", Comparison: "floor", Operand: json.RawMessage(`"262"`)},
		{Kind: "interface", Name: "containerd.config", Comparison: "exact", Operand: json.RawMessage(`["4"]`)},
		{Kind: "interface", Name: "containerd.shim", Comparison: "any-of", Operand: json.RawMessage(`["3"]`)},
	}
	for _, test := range []struct {
		name     string
		measured targetfacts.Interfaces
		want     []string
	}{
		{
			name:     "measured interfaces",
			measured: targetfacts.Interfaces{Systemd: 262, ContainerdConfig: 4, ContainerdShim: []int{2, 3}},
			want: []string{
				`requirement abi equals "katl-extension-1" is unsatisfied (target advertises []). Select a bundle supported by this release or use a target that advertises the required ABI`,
				`requirement path-class provided "core" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it`,
			},
		},
		{
			name: "unmeasured interfaces",
			want: []string{
				`requirement abi equals "katl-extension-1" is unsatisfied (target advertises []). Select a bundle supported by this release or use a target that advertises the required ABI`,
				`requirement path-class provided "core" is unsatisfied (target advertises []). Use a target that provides this path class or rebuild without the content that needs it`,
				`requirement interface "systemd" floor "262" is unsatisfied (target advertises []). Use a target whose systemd interface satisfies this or change what the extension needs`,
				`requirement interface "containerd.config" exact ["4"] is unsatisfied (target advertises []). Use a target whose containerd.config interface satisfies this or change what the extension needs`,
				`requirement interface "containerd.shim" any-of ["3"] is unsatisfied (target advertises []). Use a target whose containerd.shim interface satisfies this or change what the extension needs`,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := Evaluate(requirements, RequirementFacts(targetfacts.Facts{Interfaces: test.measured}))
			if want := strings.Join(test.want, "\n"); err == nil || err.Error() != want {
				t.Fatalf("Evaluate = %v, want %s", err, want)
			}
		})
	}
}
