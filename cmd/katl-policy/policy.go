package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const (
	repoPolicyPath  = "dev/agents/policy.toml"
	repoPolicyEnv   = "KATL_POLICY_FILE"
	localPolicyEnv  = "KATL_POLICY_LOCAL_FILE"
	localPolicyName = "policy.local.toml"
)

// selection is a model and the reasoning effort to run it at. Effort is empty
// for a tier that does not set one.
type selection struct {
	Model  string `toml:"model"`
	Effort string `toml:"effort"`
}

type host struct {
	ImplementationJobs int `toml:"implementation_jobs"`
}

// policyFile is the schema of both the repository policy and the local
// override. The override also carries Reason and Expires.
type policyFile struct {
	Version int                  `toml:"version"`
	Reason  string               `toml:"reason"`
	Expires *time.Time           `toml:"expires"`
	Tier    map[string]selection `toml:"tier"`
	Codex   map[string]selection `toml:"codex"`
	Host    host                 `toml:"host"`
}

// policy is the repository policy with any live override applied.
type policy struct {
	Version      string
	Tier         map[string]selection
	Codex        map[string]selection
	Host         host
	OverrideNote string
}

func decode(data []byte, path string) (policyFile, error) {
	var file policyFile
	decoder := toml.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return policyFile{}, fmt.Errorf("%s: %s", path, strict.String())
		}
		return policyFile{}, fmt.Errorf("%s: %w", path, err)
	}
	if file.Version < 1 {
		return policyFile{}, fmt.Errorf("%s: version must be an integer of at least 1", path)
	}
	return file, nil
}

func validateBase(file policyFile, path string) error {
	if len(file.Tier) == 0 {
		return fmt.Errorf("%s: no tiers defined", path)
	}
	for name, sel := range file.Tier {
		if sel.Model == "" {
			return fmt.Errorf("%s: tier %s has no model", path, name)
		}
	}
	for name, sel := range file.Codex {
		if sel.Model == "" || sel.Effort == "" {
			return fmt.Errorf("%s: codex role %s needs a model and an effort", path, name)
		}
	}
	if file.Host.ImplementationJobs < 1 {
		return fmt.Errorf("%s: host.implementation_jobs must be at least 1", path)
	}
	return nil
}

// loadPolicy reads the repository policy and applies the local override when
// it exists and has not expired. An expired override is ignored with a warning
// on warn. now is the instant that `expires` is compared against.
func loadPolicy(repoPath, localPath string, now time.Time, warn io.Writer) (policy, error) {
	data, err := os.ReadFile(repoPath)
	if err != nil {
		return policy{}, err
	}
	base, err := decode(data, repoPath)
	if err != nil {
		return policy{}, err
	}
	if err := validateBase(base, repoPath); err != nil {
		return policy{}, err
	}
	effective := policy{
		Version: fmt.Sprintf("r%d", base.Version),
		Tier:    cloneSelections(base.Tier),
		Codex:   cloneSelections(base.Codex),
		Host:    base.Host,
	}

	data, err = os.ReadFile(localPath)
	if errors.Is(err, fs.ErrNotExist) {
		return effective, nil
	}
	if err != nil {
		return policy{}, err
	}
	local, err := decode(data, localPath)
	if err != nil {
		return policy{}, err
	}
	if strings.TrimSpace(local.Reason) == "" {
		return policy{}, fmt.Errorf("%s: an override needs a reason", localPath)
	}
	if local.Expires != nil && !now.Before(*local.Expires) {
		fmt.Fprintf(warn, "katl-policy: ignoring the expired override %s (expired %s)\n", localPath, local.Expires.Format(time.RFC3339))
		return effective, nil
	}
	if err := applyOverride(&effective, local, localPath); err != nil {
		return policy{}, err
	}
	effective.Version += fmt.Sprintf("+l%d", local.Version)
	effective.OverrideNote = strings.TrimSpace(local.Reason)
	if local.Expires != nil {
		effective.OverrideNote += " (expires " + local.Expires.Format(time.RFC3339) + ")"
	}
	return effective, nil
}

// applyOverride merges field by field, so an override naming only a model
// keeps the repository effort. Naming a tier or role that the repository does
// not define is an error, which catches a misspelt name instead of silently
// leaving the rule unchanged.
func applyOverride(effective *policy, local policyFile, path string) error {
	for _, set := range []struct {
		kind    string
		current map[string]selection
		changes map[string]selection
	}{
		{"tier", effective.Tier, local.Tier},
		{"codex role", effective.Codex, local.Codex},
	} {
		for name, change := range set.changes {
			current, ok := set.current[name]
			if !ok {
				return fmt.Errorf("%s: unknown %s %q", path, set.kind, name)
			}
			if change.Model != "" {
				current.Model = change.Model
			}
			if change.Effort != "" {
				current.Effort = change.Effort
			}
			set.current[name] = current
		}
	}
	if local.Host.ImplementationJobs > 0 {
		effective.Host.ImplementationJobs = local.Host.ImplementationJobs
	}
	return nil
}

func cloneSelections(in map[string]selection) map[string]selection {
	out := make(map[string]selection, len(in))
	for name, sel := range in {
		out[name] = sel
	}
	return out
}

// lookup resolves a name such as "implement" or "codex.delivery".
func (p policy) lookup(name string) (selection, error) {
	set, key, kind := p.Tier, name, "tier"
	if role, ok := strings.CutPrefix(name, "codex."); ok {
		set, key, kind = p.Codex, role, "codex role"
	}
	sel, ok := set[key]
	if !ok {
		return selection{}, fmt.Errorf("unknown %s %q", kind, name)
	}
	return sel, nil
}

func (p policy) show(w io.Writer) {
	fmt.Fprintf(w, "policy %s\n", p.Version)
	if p.OverrideNote != "" {
		fmt.Fprintf(w, "override: %s\n", p.OverrideNote)
	}
	for _, name := range sortedNames(p.Tier) {
		fmt.Fprintf(w, "tier %s: %s\n", name, p.Tier[name].String())
	}
	for _, name := range sortedNames(p.Codex) {
		fmt.Fprintf(w, "codex.%s: %s\n", name, p.Codex[name].String())
	}
	fmt.Fprintf(w, "host implementation_jobs: %d\n", p.Host.ImplementationJobs)
}

func (s selection) String() string {
	if s.Effort == "" {
		return s.Model
	}
	return s.Model + " " + s.Effort
}

func sortedNames(set map[string]selection) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func localPolicyPath() string {
	if path := os.Getenv(localPolicyEnv); path != "" {
		return path
	}
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(os.Getenv("HOME"), ".local", "state")
	}
	return filepath.Join(state, "katl-dev", localPolicyName)
}

func repoPath() string {
	if path := os.Getenv(repoPolicyEnv); path != "" {
		return path
	}
	return repoPolicyPath
}
