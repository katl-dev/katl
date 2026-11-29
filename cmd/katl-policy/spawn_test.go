package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSpawn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(repoPolicyEnv, writeFile(t, dir, "policy.toml", `
version = 4
[tier.orchestrator]
model = "sonnet"
effort = "high"
[tier.implement]
model = "sonnet"
effort = "high"
[tier.search]
model = "haiku"
[codex.delivery]
model = "gpt-6.2-sol"
effort = "medium"
[host]
implementation_jobs = 7
`))
	t.Setenv(localPolicyEnv, filepath.Join(dir, "absent.toml"))

	project := t.TempDir()
	agents := filepath.Join(project, ".claude", "agents")
	if err := os.MkdirAll(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, agents, "katl-orchestrator.md", "---\nname: katl-orchestrator\nmodel: opus\n---\nbody\n")
	t.Setenv("CLAUDE_PROJECT_DIR", project)

	for _, tc := range []struct {
		name    string
		payload string
		deny    []string // fragments of the reason; none means allow
		warns   bool
	}{
		{
			name:    "mismatched model",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"opus"}}`,
			deny:    []string{"sonnet", "policy r4", "implement"},
		},
		{
			name:    "engineer on the implement tier",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-engineer","model":"opus"}}`,
			deny:    []string{"sonnet", "policy r4", "implement", "katl-engineer"},
		},
		{
			name:    "engineer on its tier's model",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-engineer","model":"sonnet"}}`,
		},
		{
			name:    "matching alias",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"sonnet"}}`,
		},
		{
			name:    "matching full model identifier",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"Explore","model":"claude-haiku-4-5"}}`,
		},
		{
			name:    "search tier rejects a larger model",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"log-reader","model":"opus"}}`,
			deny:    []string{"haiku", "policy r4"},
		},
		{
			name:    "agent definition default mismatches",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-orchestrator"}}`,
			deny:    []string{"sonnet", "policy r4", "agent definition"},
		},
		{
			name:    "explicit model overrides a mismatching definition",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-orchestrator","model":"sonnet"}}`,
		},
		{
			name:    "unknown agent type",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"general-purpose","model":"opus"}}`,
		},
		{
			name:    "other tool",
			payload: `{"tool_name":"Bash","tool_input":{"command":"true"}}`,
		},
		{
			name:    "no model is determinable",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer"}}`,
		},
		{name: "malformed payload", payload: `{"tool_name":`, warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := run([]string{"check-spawn"}, strings.NewReader(tc.payload), &stdout, &stderr, now); err != nil {
				t.Fatalf("check-spawn must never fail the hook: %v", err)
			}

			if tc.warns != (stderr.Len() > 0) {
				t.Errorf("stderr = %q, want a warning: %v", &stderr, tc.warns)
			}
			if tc.deny == nil {
				if stdout.Len() != 0 {
					t.Fatalf("unexpected decision %q", &stdout)
				}
				return
			}
			var decision hookDecision
			if err := json.Unmarshal(stdout.Bytes(), &decision); err != nil {
				t.Fatalf("decision %q is not JSON: %v", &stdout, err)
			}
			out := decision.HookSpecificOutput
			if out.HookEventName != "PreToolUse" || out.PermissionDecision != "deny" {
				t.Fatalf("decision = %+v, want a PreToolUse deny", out)
			}
			for _, fragment := range tc.deny {
				if !strings.Contains(out.PermissionDecisionReason, fragment) {
					t.Errorf("reason %q lacks %q", out.PermissionDecisionReason, fragment)
				}
			}
		})
	}
}

func TestCheckSpawnAllowsWhenPolicyUnreadable(t *testing.T) {
	t.Setenv(repoPolicyEnv, filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv(localPolicyEnv, filepath.Join(t.TempDir(), "absent.toml"))

	var stdout, stderr bytes.Buffer
	payload := `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"opus"}}`
	if err := run([]string{"check-spawn"}, strings.NewReader(payload), &stdout, &stderr, now); err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "allowing the spawn unchecked") {
		t.Errorf("stdout = %q, stderr = %q; want an unchecked allow with a warning", &stdout, &stderr)
	}
}
