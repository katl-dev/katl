package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/installer/operation"
)

// A plan that leaves the operator to copy the operation ID out of prose, and
// to reassemble the command from the runbook, invites a wrong ID or mount.
func TestRepairPlanPrintsTheApplyCommand(t *testing.T) {
	var out bytes.Buffer
	plan := operation.JournalRepairPlan{
		Node: operation.RepairNode{Name: "cp-1", MachineID: "351b3f81"},
		Operations: []operation.JournalRepairEntry{
			{OperationID: "op-1", Status: operation.RepairFork, Sequence: 7, Original: "a.json", Spurious: "b.json"},
			{OperationID: "op-2", Status: operation.RepairAlready},
		},
	}
	if err := writeRepairPlan(&out, "/mnt/katl-var", plan); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"katlc operations repair-journal --state-mount /mnt/katl-var --operation op-1 --apply",
		"operation op-2: already-repaired",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plan output lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "--operation op-2") {
		t.Errorf("plan offers to repair an operation that is already repaired:\n%s", got)
	}
}
