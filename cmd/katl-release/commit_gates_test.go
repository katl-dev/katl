package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const (
	rcCommitGatesURL = "https://github.com/katl-dev/katl/actions/runs/7/attempts/1"
	ltsImagesJob     = "Build / VM regression (lts) / images"
	ltsScenarioJob   = "Build / VM regression (lts) / VM / lifecycle"
)

func releaseCommitJobs(run int64) []map[string]any {
	jobs := []map[string]any{{"name": "Build / Release validation"}, {"name": "Build / Release unit tests"}}
	for _, flavour := range []string{"standard", "lts"} {
		prefix := fmt.Sprintf("Build / VM regression (%s) / ", flavour)
		jobs = append(jobs, map[string]any{
			"name": prefix + "images",
			"steps": []map[string]string{
				{"name": "Resolve Kubernetes candidate", "conclusion": "skipped"},
			},
		})
		for _, name := range []string{"plan", "VM / cluster", "VM / config", "VM / lifecycle", "VM / encryption", "VM / readdress", "VM / two-node"} {
			jobs = append(jobs, map[string]any{"name": prefix + name})
		}
	}
	for _, job := range jobs {
		job["run_id"], job["run_attempt"], job["head_sha"] = run, 1, readerHead
		job["status"], job["conclusion"] = "completed", "success"
	}
	return jobs
}

func setReleaseCommitJobs(f *fakeGitHub, run int64, jobs []map[string]any, count int) {
	endpoint := fmt.Sprintf("%sactions/runs/%d/attempts/1/jobs?per_page=100", repoPrefix, run)
	f.pages[endpoint] = []any{map[string]any{"total_count": count, "jobs": jobs}}
}

func omitReleaseJob(jobs []map[string]any, name string) []map[string]any {
	return slices.DeleteFunc(jobs, func(job map[string]any) bool { return job["name"] == name })
}

func TestFinalDispatchCommitGates(t *testing.T) {
	type gateCase struct {
		name          string
		edit          func([]map[string]any) []map[string]any
		countMismatch bool
		skipUnit      bool
		run           []string
	}
	tests := []gateCase{
		{name: "complete RC", skipUnit: true, run: []string{}},
		{name: "no RC commit gates", edit: func(jobs []map[string]any) []map[string]any { return jobs[:1] }, run: []string{"standard", "lts"}},
		{name: "incomplete listing", countMismatch: true, run: []string{"standard", "lts"}},
		{name: "ambiguous unit", edit: func(jobs []map[string]any) []map[string]any { return append(jobs, jobs[1]) }, run: []string{}},
		{name: "missing one scenario", edit: func(jobs []map[string]any) []map[string]any { return omitReleaseJob(jobs, ltsScenarioJob) }, skipUnit: true, run: []string{"lts"}},
	}
	for _, field := range []struct {
		name  string
		key   string
		value any
	}{
		{"different commit", "head_sha", strings.Repeat("2", 40)},
		{"different run", "run_id", 9},
		{"different attempt", "run_attempt", 2},
		{"skipped", "conclusion", "skipped"},
		{"failed", "conclusion", "failure"},
		{"cancelled", "conclusion", "cancelled"},
		{"in progress", "status", "in_progress"},
	} {
		tests = append(tests, gateCase{
			name: field.name, skipUnit: true, run: []string{"lts"},
			edit: func(jobs []map[string]any) []map[string]any {
				for _, job := range jobs {
					if job["name"] == ltsImagesJob {
						job[field.key] = field.value
					}
				}
				return jobs
			},
		})
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f, attestation := finalWorld(t)
			r := newTestReader(f)
			r.self = 8
			r.provenance = &provenance{call: attestation.call, repository: repository}

			jobs := releaseCommitJobs(7)
			if test.edit != nil {
				jobs = test.edit(jobs)
			}
			count := len(jobs)
			if test.countMismatch {
				count++
			}
			setReleaseCommitJobs(f, 7, jobs, count)

			var out bytes.Buffer
			err := next(context.Background(), []string{"--ref", "refs/heads/release/2026.12.1", "--dispatch", readerHead}, &out, r)
			if err != nil {
				t.Fatal(err)
			}
			var got nextDecision
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			gates := got.CommitGates
			if got.Action != "final" || gates == nil || gates.SkipUnit != test.skipUnit || !slices.Equal(gates.VMFlavours, test.run) {
				t.Fatalf("final decision = %s, want skip unit %t and run %v", out.String(), test.skipUnit, test.run)
			}
			for _, gate := range []struct {
				name   string
				reused bool
			}{{"unit checks", test.skipUnit}, {"standard VM regression", !slices.Contains(test.run, "standard")}, {"lts VM regression", !slices.Contains(test.run, "lts")}} {
				if strings.Contains(gates.Summary, gate.name) != gate.reused {
					t.Errorf("summary %q, want %q reported as reused = %t", gates.Summary, gate.name, gate.reused)
				}
			}
			if reused := test.skipUnit || len(test.run) < 2; strings.Contains(gates.Summary, rcCommitGatesURL) != reused {
				t.Errorf("summary %q, want recorded RC attempt link = %t", gates.Summary, reused)
			}
		})
	}
}
