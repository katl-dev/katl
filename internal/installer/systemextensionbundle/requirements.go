package systemextensionbundle

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionrelease"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/releaseversion"
	"github.com/katl-dev/katl/internal/targetfacts"
)

type Facts struct {
	ABIVersions []string
	PathClasses []string
	Interfaces  map[string][]string
}

var interfaceComparisons = map[string]string{
	"systemd":           "floor",
	"containerd.config": "exact",
	"containerd.shim":   "any-of",
}

var (
	requirementToken = regexp.MustCompile(`^[a-z][a-z0-9]*([.-][a-z0-9]+)*$`)
	interfaceVersion = regexp.MustCompile(`^[1-9][0-9]*$`)
	moduleName       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	handlerName      = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	directoryName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

func validateRequirements(requirements []extensionfacts.Requirement) error {
	if len(requirements) < 1 || len(requirements) > 64 {
		return fmt.Errorf("requires must contain 1 to 64 entries")
	}
	abis := 0
	pathClasses := make(map[string]bool)
	interfaces := make(map[string]bool)
	for _, requirement := range requirements {
		subject, err := validateRequirement(requirement)
		if err != nil {
			return fmt.Errorf("requirement %s: %w", requirementLabel(requirement), err)
		}
		switch requirement.Kind {
		case "abi":
			abis++
		case "path-class":
			if pathClasses[subject] {
				return fmt.Errorf("duplicate path-class requirement %q", subject)
			}
			pathClasses[subject] = true
		case "interface":
			if interfaces[subject] {
				return fmt.Errorf("duplicate interface requirement %q", subject)
			}
			interfaces[subject] = true
		}
	}
	if abis != 1 {
		return fmt.Errorf("requires must contain exactly one abi requirement")
	}
	return nil
}

func validateRequirement(r extensionfacts.Requirement) (string, error) {
	if r.Kind != "interface" && r.Name != "" {
		return "", fmt.Errorf("name is only allowed for interface requirements")
	}
	var comparison string
	switch r.Kind {
	case "abi", "kernel-config":
		comparison = "equals"
	case "path-class":
		comparison = "provided"
	case "interface":
		comparison = interfaceComparisons[r.Name]
		if comparison == "" {
			return "", fmt.Errorf("unknown interface %q", r.Name)
		}
	case "kernel-module":
		comparison = "present"
	case "extension":
		comparison = "selected"
	default:
		return "", fmt.Errorf("unknown requirement kind %q", r.Kind)
	}
	if r.Comparison != comparison {
		return "", fmt.Errorf("comparison must be %q, got %q", comparison, r.Comparison)
	}
	if len(r.Operand) == 0 {
		return "", fmt.Errorf("operand is required")
	}

	// Decode each operand before rejecting kinds whose evaluators are deferred.
	var operand string
	switch r.Kind {
	case "kernel-config":
		var config map[string]string
		if err := json.Unmarshal(r.Operand, &config); err != nil || len(config) != 2 ||
			!strings.HasPrefix(config["option"], "CONFIG_") || config["option"] == "CONFIG_" || config["value"] == "" {
			return "", fmt.Errorf("operand must be an object with a CONFIG_ option and a non-empty value")
		}
	case "interface":
		if r.Comparison == "floor" {
			if err := json.Unmarshal(r.Operand, &operand); err != nil || !interfaceVersion.MatchString(operand) {
				return "", fmt.Errorf("operand must be a positive decimal version string")
			}
		} else {
			var versions []string
			if err := json.Unmarshal(r.Operand, &versions); err != nil || len(versions) < 1 || len(versions) > 16 {
				return "", fmt.Errorf("operand must be an array of 1 to 16 version strings")
			}
			seen := make(map[string]bool, len(versions))
			for _, version := range versions {
				if !interfaceVersion.MatchString(version) || seen[version] {
					return "", fmt.Errorf("operand versions must be unique positive decimal strings")
				}
				seen[version] = true
			}
		}
		return r.Name, nil
	default:
		if err := json.Unmarshal(r.Operand, &operand); err != nil || operand == "" {
			return "", fmt.Errorf("operand must be a non-empty string")
		}
		switch r.Kind {
		case "abi", "path-class":
			if !requirementToken.MatchString(operand) {
				return "", fmt.Errorf("invalid operand %q", operand)
			}
			return operand, nil
		case "kernel-module":
			if !moduleName.MatchString(operand) {
				return "", fmt.Errorf("invalid module name %q", operand)
			}
		case "extension":
			if err := extensionrelease.ValidateRepository(operand); err != nil {
				return "", err
			}
		}
	}
	return "", fmt.Errorf("no evaluator for %q", r.Kind)
}

func validateClaims(claims []extensionfacts.Claim) error {
	if len(claims) > 256 {
		return fmt.Errorf("claims must contain at most 256 entries")
	}
	seen := make(map[extensionfacts.Claim]bool, len(claims))
	for _, claim := range claims {
		if err := validateClaim(claim); err != nil {
			return err
		}
		if seen[claim] {
			return fmt.Errorf("duplicate %s claim %q", claim.Kind, claim.Name)
		}
		seen[claim] = true
	}
	return nil
}

func validateClaim(claim extensionfacts.Claim) error {
	var pattern *regexp.Regexp
	switch claim.Kind {
	case "containerd.runtime":
		pattern = handlerName
	case "state-directory", "cache-directory", "logs-directory", "runtime-directory":
		pattern = directoryName
	case extensionfacts.ReplacesUnitClaim:
		if !manifest.ValidSystemdUnitName(claim.Name) || manifest.ProtectedSystemdUnit(claim.Name) {
			return fmt.Errorf("invalid %s claim name %q: name a systemd unit that KatlOS does not protect", claim.Kind, claim.Name)
		}
		return nil
	default:
		return fmt.Errorf("unknown claim kind %q", claim.Kind)
	}
	if !pattern.MatchString(claim.Name) {
		return fmt.Errorf("invalid %s claim name %q", claim.Kind, claim.Name)
	}
	return nil
}

// RequirementFacts is what requirements are evaluated against on a target with
// these measured facts. An interface the target does not measure advertises no
// value. Measured facts name no ABI version or path class.
func RequirementFacts(facts targetfacts.Facts) Facts {
	interfaces := make(map[string][]string)
	advertise := func(name string, versions ...int) {
		for _, version := range versions {
			if version > 0 {
				interfaces[name] = append(interfaces[name], strconv.Itoa(version))
			}
		}
	}
	advertise("systemd", facts.Interfaces.Systemd)
	advertise("containerd.config", facts.Interfaces.ContainerdConfig)
	advertise("containerd.shim", facts.Interfaces.ContainerdShim...)
	return Facts{Interfaces: interfaces}
}

// Evaluate checks decoded requirements against the facts the target supplies.
func Evaluate(requires []extensionfacts.Requirement, facts Facts) error {
	var failures []error
	for _, requirement := range requires {
		var values []string
		switch requirement.Kind {
		case "abi":
			values = facts.ABIVersions
		case "path-class":
			values = facts.PathClasses
		case "interface":
			values = facts.Interfaces[requirement.Name]
		}
		if !satisfiedBy(requirement, values) {
			message := fmt.Sprintf("requirement %s %s %s is unsatisfied (target advertises %q)",
				requirementLabel(requirement), requirement.Comparison, operandLabel(requirement.Operand), values)
			switch requirement.Kind {
			case "abi":
				message += ". Select a bundle supported by this release or use a target that advertises the required ABI"
			case "path-class":
				message += ". Use a target that provides this path class or rebuild without the content that needs it"
			case "interface":
				message += fmt.Sprintf(". Use a target whose %s interface satisfies this or change what the extension needs", requirement.Name)
			default:
				message += ". This release cannot evaluate it. Select a bundle that does not declare it"
			}
			failures = append(failures, errors.New(message))
		}
	}
	return errors.Join(failures...)
}

func requirementLabel(r extensionfacts.Requirement) string {
	if r.Name != "" {
		return fmt.Sprintf("%s %q", r.Kind, r.Name)
	}
	return r.Kind
}

// operandLabel keeps an operand on one line: a stored record holds it indented.
func operandLabel(operand json.RawMessage) string {
	var compact bytes.Buffer
	if err := json.Compact(&compact, operand); err != nil {
		return string(operand)
	}
	return compact.String()
}

func satisfiedBy(r extensionfacts.Requirement, values []string) bool {
	switch r.Comparison {
	case "equals", "provided":
		var operand string
		return json.Unmarshal(r.Operand, &operand) == nil && slices.Contains(values, operand)
	case "floor":
		var floor string
		if len(values) != 1 || !interfaceVersion.MatchString(values[0]) || json.Unmarshal(r.Operand, &floor) != nil {
			return false
		}
		// Canonical decimal strings can be compared without an integer size limit.
		return cmp.Or(cmp.Compare(len(values[0]), len(floor)), strings.Compare(values[0], floor)) >= 0
	case "exact", "any-of":
		if r.Comparison == "exact" && len(values) != 1 {
			return false
		}
		var accepted []string
		if json.Unmarshal(r.Operand, &accepted) != nil {
			return false
		}
		for _, value := range values {
			if slices.Contains(accepted, value) {
				return true
			}
		}
	}
	return false
}

// ErrUnknownTargetVersion refuses a v3 bundle that has no target version to be
// judged against, which is not a target that lacks the ABI.
var ErrUnknownTargetVersion = errors.New("the target KatlOS version is unknown, and a v3 extension is admitted only against a known one")

// evaluateRelease refuses at acquisition what the target's version alone
// decides. Interfaces need the target's measured facts, which Decide reads.
func evaluateRelease(bundle Bundle, target extensionrelease.Target) error {
	if bundle.ArtifactKind != ABIArtifactKind {
		return nil
	}
	if target.Version == "" {
		return fmt.Errorf("extension %q: %w", bundle.Name, ErrUnknownTargetVersion)
	}
	requires := slices.DeleteFunc(slices.Clone(bundle.Requires), func(r extensionfacts.Requirement) bool { return r.Kind == "interface" })
	if err := Evaluate(requires, abiFacts(target.Version)); err != nil {
		return fmt.Errorf("extension %q: %w", bundle.Name, err)
	}
	return nil
}

// abiFacts is what a runtime of this version advertises of the extension ABI.
// The ABI is not settled, so only a development build advertises it. No
// published release has that stage, and a version outside the release grammar
// advertises nothing.
func abiFacts(version string) Facts {
	parsed, err := releaseversion.Parse(version)
	if err != nil || parsed.Stage != releaseversion.Dev {
		return Facts{}
	}
	return Facts{ABIVersions: []string{ABI}, PathClasses: []string{"core", "systemd.units"}}
}
