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
