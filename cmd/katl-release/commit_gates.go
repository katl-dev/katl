package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/runstatus"
	"github.com/katl-dev/katl/internal/vmtestlane"
)

const (
	releaseUnitJob  = "Build / Release unit tests"
	releaseVMPrefix = "Build / VM regression (%s) / "
)

type commitGates struct {
	SkipUnit   bool     `json:"skip_unit"`
	VMFlavours []string `json:"vm_flavours"`
	Summary    string   `json:"summary,omitempty"`
}

func candidateGates(d releasestate.Decision, in releasestate.Inputs) commitGates {
	all := commitGates{VMFlavours: flavour.Supported()}
	record := d.CandidateRecord
	if record == nil || record.Phase != releasestate.Qualified || record.Commit != d.Commit {
		return all
	}
	attempt := in.Attempts[record.Attempt]
	if attempt.Run.Status != "completed" {
		return all
	}

	gates := missingCommitGates(attempt, record.Attempt, d.Commit)
	var reused []string
	if gates.SkipUnit {
		reused = append(reused, "unit checks")
	}
	for _, name := range all.VMFlavours {
		if !slices.Contains(gates.VMFlavours, name) {
			reused = append(reused, name+" VM regression")
		}
	}
	if len(reused) > 0 {
		gates.Summary = fmt.Sprintf("Reused %s from [%s](%s).", strings.Join(reused, ", "), record.Tag, record.URL)
	}
	return gates
}

// missingCommitGates checks independent commit gates in one attempt. The
// release workflow invokes hosted VM regression with the complete default
// plan at this commit, so every lane in that plan must have run.
func missingCommitGates(attempt releasestate.Attempt, id runstatus.Attempt, commit string) commitGates {
	gates := commitGates{VMFlavours: flavour.Supported()}
	if !attempt.JobsComplete || attempt.Run.ID != id.Run || attempt.Run.Attempt != id.Number || attempt.Run.SHA != commit {
		return gates
	}

	jobs := slices.Clone(attempt.Jobs)
	for i := range jobs {
		job := &jobs[i]
		if job.Run != id.Run || job.Attempt != id.Number || job.Commit != commit || job.Status != "completed" {
			// Keep the name so a duplicate or an inherited matrix job
			// cannot disappear from the evidence check.
			job.Conclusion = ""
		}
	}
	unit, err := uniqueJobConclusion(jobs, releaseUnitJob)
	gates.SkipUnit = err == nil && unit == "success"

	required := []string{"plan"}
	for _, lane := range vmtestlane.All() {
		required = append(required, vmScenarioPrefix+lane.Name)
	}
	gates.VMFlavours = slices.DeleteFunc(gates.VMFlavours, func(name string) bool {
		return requireVMFlavour(jobs, releaseVMPrefix, name, required) == nil
	})
	return gates
}

func requireFinalCommitGates(d releasestate.Decision, in releasestate.Inputs, id runstatus.Attempt) error {
	needed := candidateGates(d, in)
	local := missingCommitGates(in.Attempts[id], id, d.Commit)
	if !needed.SkipUnit && !local.SkipUnit {
		return errors.New("this final attempt has no successful release unit tests and the candidate supplies no evidence for them. Dispatch Release again.")
	}
	for _, name := range needed.VMFlavours {
		if slices.Contains(local.VMFlavours, name) {
			return fmt.Errorf("this final attempt has no complete %s VM regression and the candidate supplies no evidence for it. Dispatch Release again.", name)
		}
	}
	return nil
}
