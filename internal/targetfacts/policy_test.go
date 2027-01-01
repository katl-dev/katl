package targetfacts

import "testing"

func TestPolicyRefusesLegacyConflicts(t *testing.T) {
	if ExtensionPolicy().RefusesLegacyConflicts() {
		t.Error("the shipped policy refuses legacy conflicts before a legacy rule exists")
	}
	for rule, want := range map[string]bool{"": false, "none": false, "accept-and-warn": true} {
		if got := (Policy{LegacyAcceptanceRule: rule}).RefusesLegacyConflicts(); got != want {
			t.Errorf("rule %q refuses = %t, want %t", rule, got, want)
		}
	}
}

// A warning that names no series tells an operator nothing, so the release that
// sets the rule must state the series with it.
func TestShippedPolicyNamesTheRefusingSeries(t *testing.T) {
	if series, warns := ExtensionPolicy().LegacyRefusal(); warns && series == "" {
		t.Error("the shipped policy warns about legacy bundles without naming the series that refuses them")
	}
}
