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

// spawnTiers maps a Claude Code agent type to the policy tier that sets its
// model. Types that are absent are not governed by the policy.
var spawnTiers = map[string]string{
	"katl-main":         "main",
	"katl-architect":    "architect",
	"katl-orchestrator": "orchestrator",
	"katl-engineer":     "implement",
	"implementer":       "implement",
	"debugger":          "implement",
	"katl-reviewer":     "design-review",
	"Plan":              "design-review",
	"katl-journey":      "mechanical",
	"verifier":          "verifier",
	"Explore":           "search",
	"log-reader":        "search",
}

type hookPayload struct {
	ToolName  string `json:"tool_name"`
	Cwd       string `json:"cwd"`
	ToolInput struct {
		SubagentType string `json:"subagent_type"`
		Model        string `json:"model"`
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
	tier, governed := spawnTiers[agent]
	if !governed {
		return "", nil
	}
	want, err := p.lookup(tier)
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
	return fmt.Sprintf("Agent policy %s: the %s tier runs on %s, but the %s is %q for %s. Spawn it with model %q.",
		p.Version, tier, want.Model, source, model, agent, want.Model), nil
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
