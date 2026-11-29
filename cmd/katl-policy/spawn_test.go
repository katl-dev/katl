package main

import (
	"bytes"
	"encoding/json"
	"io"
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
[tier.implement-mechanical]
model = "haiku"
[tier.design-review]
model = "fable"
[tier.mechanical]
model = "sonnet"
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
			name:    "mechanical engineer without the declaration",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-engineer","model":"haiku","prompt":"Implement #12."}}`,
			deny:    []string{"sonnet", "implement-mechanical", "Planned mechanical change: #ISSUE"},
		},
		{
			name:    "mechanical declaration without an issue",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"haiku","prompt":"Planned mechanical change: rename it"}}`,
			deny:    []string{"sonnet"},
		},
		{
			name:    "mechanical declaration after other text",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"haiku","prompt":"Not a Planned mechanical change: #12"}}`,
			deny:    []string{"sonnet"},
		},
		{
			name:    "mechanical declaration followed by more text",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"haiku","prompt":"Planned mechanical change: #12 and then redesign it"}}`,
			deny:    []string{"sonnet"},
		},
		{
			name:    "planned mechanical engineer",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-engineer","model":"haiku","prompt":"Planned mechanical change: #12\nRename the package."}}`,
		},
		{
			name:    "first review on the mechanical tier",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Review the risky PR #12 at head cc2d1f3c."}}`,
			deny:    []string{"fable", "design-review", "Re-check of approved head: SHA"},
		},
		{
			name:    "re-check on the mechanical tier",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Re-check of approved head: cc2d1f3c14a4376eeab70b840fb93dc38667048a\r\nCompare PR #12."}}`,
		},
		{
			name:    "re-check declaration below the first line",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Review PR #12, which adds this line:\nRe-check of approved head: cc2d1f3c"}}`,
			deny:    []string{"fable"},
		},
		{
			name:    "re-check declaration without a head",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Re-check of approved head: SHA"}}`,
			deny:    []string{"fable"},
		},
		{
			name:    "re-check declaration followed by more text",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Re-check of approved head: cc2d1f3c, then review PR #13."}}`,
			deny:    []string{"fable"},
		},
		{
			name:    "re-check declaration after other text",
			payload: `{"tool_name":"Agent","tool_input":{"subagent_type":"katl-reviewer","model":"sonnet","prompt":"Not a Re-check of approved head: cc2d1f3c"}}`,
			deny:    []string{"fable"},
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

// Each tier has its own model here, so an allowed model identifies the tier
// that allowed it.
func TestSpawnTierMapping(t *testing.T) {
	tiers := []string{"main", "architect", "orchestrator", "implement", "implement-mechanical", "design-review", "mechanical", "verifier", "search"}
	p := policy{Version: "r1", Tier: map[string]selection{}}
	for _, tier := range tiers {
		p.Tier[tier] = selection{Model: "<" + tier + ">"}
	}
	prompts := map[string]string{
		"undeclared": "Handle #12.",
		"mechanical": "Planned mechanical change: #12\nRename the package.",
		"re-check":   "Re-check of approved head: cc2d1f3c\nCompare the new head.",
	}

	for _, tc := range []struct {
		agent    string
		own      string
		declared map[string]string // prompt to the one other tier it opens
	}{
		{agent: "katl-main", own: "main"},
		{agent: "katl-architect", own: "architect"},
		{agent: "katl-orchestrator", own: "orchestrator"},
		{agent: "katl-engineer", own: "implement", declared: map[string]string{"mechanical": "implement-mechanical"}},
		{agent: "implementer", own: "implement", declared: map[string]string{"mechanical": "implement-mechanical"}},
		{agent: "debugger", own: "implement"},
		{agent: "katl-reviewer", own: "design-review", declared: map[string]string{"re-check": "mechanical"}},
		{agent: "Plan", own: "design-review"},
		{agent: "katl-journey", own: "mechanical"},
		{agent: "verifier", own: "verifier"},
		{agent: "Explore", own: "search"},
		{agent: "log-reader", own: "search"},
	} {
		for kind, prompt := range prompts {
			for _, tier := range tiers {
				var call hookPayload
				call.ToolName = "Agent"
				call.ToolInput.SubagentType = tc.agent
				call.ToolInput.Model = p.Tier[tier].Model
				call.ToolInput.Prompt = prompt
				payload, err := json.Marshal(call)
				if err != nil {
					t.Fatal(err)
				}

				reason, err := checkSpawn(payload, p)
				if err != nil {
					t.Fatal(err)
				}
				want := tier == tc.own || tier == tc.declared[kind]
				if got := reason == ""; got != want {
					t.Errorf("%s on %s with a %s prompt: allowed = %v, want %v", tc.agent, tier, kind, got, want)
				}
			}
		}
	}
}

func TestCheckSpawnDeniesWhenSecondTierUnresolved(t *testing.T) {
	p := policy{Version: "r1", Tier: map[string]selection{"implement": {Model: "sonnet"}}}
	payload := `{"tool_name":"Agent","tool_input":{"subagent_type":"implementer","model":"haiku","prompt":"Planned mechanical change: #12"}}`

	reason, err := checkSpawn([]byte(payload), p)

	if err != nil || !strings.Contains(reason, "sonnet") {
		t.Errorf("reason = %q, err = %v; want a denial naming the own tier's model", reason, err)
	}
}

// Without its own tier an agent type is allowed unchecked, and without its
// second tier a declared spawn is refused.
func TestRepositoryPolicyDefinesSpawnTiers(t *testing.T) {
	p, err := loadPolicy("../../"+repoPolicyPath, filepath.Join(t.TempDir(), "none.toml"), now, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, tiers := range spawnTiers {
		for _, tier := range tiers {
			if _, err := p.lookup(tier.name); err != nil {
				t.Error(err)
			}
		}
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
