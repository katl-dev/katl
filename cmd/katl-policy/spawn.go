package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// spawnTier is a policy tier an agent type may run on. An agent type's own tier
// comes first and needs no declaration. Every other tier needs the first line of
// the prompt to declare the work that the policy gives that tier. The hook sees
// only the caller's words: it checks the form of the declaration and cannot
// verify it. Only the first line counts, so a brief that quotes a declaration
// further down does not change its tier.
type spawnTier struct {
	name        string
	declaration *regexp.Regexp
	form        string // the declaration as a denial states it
}

var (
	mechanicalChange = spawnTier{
		name:        "implement-mechanical",
		declaration: regexp.MustCompile(`^Planned mechanical change: #[0-9]+$`),
		form:        "Planned mechanical change: #ISSUE",
	}
	reCheck = spawnTier{
		name:        "mechanical",
		declaration: regexp.MustCompile(`^Re-check of approved head: [0-9a-f]{7,40}$`),
		form:        "Re-check of approved head: SHA",
	}
)

// spawnTiers maps a Claude Code agent type to the policy tiers that set its
// model. Types that are absent are not governed by the policy.
// dev/agents/README.md states each declaration.
var spawnTiers = map[string][]spawnTier{
	"katl-main":         {{name: "main"}},
	"katl-architect":    {{name: "architect"}},
	"katl-orchestrator": {{name: "orchestrator"}},
	"katl-engineer":     {{name: "implement"}, mechanicalChange},
	"implementer":       {{name: "implement"}, mechanicalChange},
	"debugger":          {{name: "implement"}},
	"katl-reviewer":     {{name: "design-review"}, reCheck},
	"Plan":              {{name: "design-review"}},
	"katl-journey":      {{name: "mechanical"}},
	"verifier":          {{name: "verifier"}},
	"Explore":           {{name: "search"}},
	"log-reader":        {{name: "search"}},
}

type hookPayload struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		SubagentType string `json:"subagent_type"`
		Model        string `json:"model"`
		Prompt       string `json:"prompt"`
	} `json:"tool_input"`
}

type hookDecision struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// checkSpawn returns the reason to deny an Agent spawn, or "" to allow it.
func checkSpawn(payload []byte, p policy) (string, error) {
	var call hookPayload
	if err := json.Unmarshal(payload, &call); err != nil {
		return "", fmt.Errorf("malformed hook payload: %w", err)
	}
	if call.ToolName != "Agent" && call.ToolName != "Task" {
		return "", nil
	}
	agent := call.ToolInput.SubagentType
	tiers, governed := spawnTiers[agent]
	if !governed {
		return "", nil
	}
	own := tiers[0].name
	want, err := p.lookup(own)
	if err != nil {
		return "", err
	}

	model := call.ToolInput.Model
	source := "requested model"
	if model == "" {
		project := os.Getenv("CLAUDE_PROJECT_DIR")
		if project == "" {
			project = call.Cwd
		}
		model = definitionModel(filepath.Join(project, ".claude", "agents", agent+".md"))
		source = "agent definition model"
	}
	// A spawn with no model inherits its parent's, which the hook cannot see.
	if model == "" || modelMatches(model, want.Model) {
		return "", nil
	}
	reason := fmt.Sprintf("Agent policy %s: the %s tier runs on %s, but the %s is %q for %s. Spawn it with model %q.",
		p.Version, own, want.Model, source, model, agent, want.Model)

	first, _, _ := strings.Cut(call.ToolInput.Prompt, "\n")
	first = strings.TrimRight(first, " \t\r")
	for _, other := range tiers[1:] {
		sel, err := p.lookup(other.name)
		// An error would allow the spawn, which the own tier already refuses.
		if err != nil {
			continue
		}
		if modelMatches(model, sel.Model) && other.declaration.MatchString(first) {
			return "", nil
		}
		reason += fmt.Sprintf(" It may run on the %s tier's %s only when that is the work and the first line of its prompt is %q.",
			other.name, sel.Model, other.form)
	}
	return reason, nil
}

// modelMatches accepts an alias such as "sonnet" and a full identifier such
// as "claude-sonnet-5-5" for the same family.
func modelMatches(got, want string) bool {
	return strings.Contains(strings.ToLower(got), strings.ToLower(want))
}

var modelLine = regexp.MustCompile(`^model:\s*(\S+)\s*$`)

// definitionModel returns the `model:` of an agent definition's frontmatter,
// or "" when the file or the field is absent.
func definitionModel(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() || scanner.Text() != "---" {
		return ""
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "---" {
			return ""
		}
		if match := modelLine.FindStringSubmatch(line); match != nil {
			return match[1]
		}
	}
	return ""
}

func denial(reason string) ([]byte, error) {
	var decision hookDecision
	decision.HookSpecificOutput.HookEventName = "PreToolUse"
	decision.HookSpecificOutput.PermissionDecision = "deny"
	decision.HookSpecificOutput.PermissionDecisionReason = reason
	return json.Marshal(decision)
}
