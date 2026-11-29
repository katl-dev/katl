package systemextensionbundle

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/systemdtext"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// ADR-020, Integration hooks. The whole-selection merge and provenance of
// effective fields are evaluated by the plan, using only validated inputs.
func (i *inspector) containerd(name string, data []byte) {
	config, version, err := targetfacts.DecodeContainerdConfig(data)
	if err != nil {
		i.reject("containerd.runtime", name, "%v. Write a versioned runtimes drop-in", err)
		return
	}
	i.configVersion, i.configPath = version, name
	if i.target.Interfaces.ContainerdConfig > 0 && version != i.target.Interfaces.ContainerdConfig {
		i.reject("containerd.config", name, "version %d differs from the target's version %d. Use the target's configuration version", version, i.target.Interfaces.ContainerdConfig)
	}
	if i.target.Interfaces.ContainerdRuntimePlugin == "" {
		i.lacks("CRI runtime plugin")
	}
	handlers, err := targetfacts.ContainerdRuntimeHandlers(config, i.target.Interfaces.ContainerdRuntimePlugin)
	if err != nil {
		i.reject("containerd.runtime", name, "%v. Declare only runtime handler tables the target's containerd reads", err)
		return
	}
	for _, handler := range slices.Sorted(maps.Keys(handlers)) {
		i.claim(name, extensionfacts.Claim{Kind: "containerd.runtime", Name: handler}, i.target.Policy.ReservedHandlerNames)
	}
}

// ADR-020, Users, state, configuration and units. Inspect the directives that
// claim directories on the host from the unit and each of its own drop-ins.
func (i *inspector) unit(name string, data []byte) {
	if strings.ContainsRune(string(data), 0) {
		i.reject("systemd unit", name, "unit contains NUL. Remove the unexpected bytes")
		return
	}
	unit := name
	if parent, dropIn := strings.CutSuffix(path.Dir(name), ".d"); dropIn {
		unit = parent
	}
	account := i.unitAccounts[unit]
	if account == nil {
		account = &unitAccount{}
		i.unitAccounts[unit] = account
	}

	section := ""
	var pending strings.Builder
	for line := range systemdtext.Lines(string(data)) {
		line = strings.Trim(line, " \t\r")
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if prefix, more := strings.CutSuffix(line, "\\"); more {
			pending.WriteString(prefix)
			pending.WriteByte(' ')
			continue
		}
		if pending.Len() != 0 {
			pending.WriteString(line)
			line = pending.String()
			pending.Reset()
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		if section != "Service" && section != "Socket" && section != "Mount" && section != "Swap" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key, value = strings.Trim(key, " \t\r"), strings.Trim(value, " \t\r")
		var kind string
		switch key {
		case "StateDirectory":
			kind = "state-directory"
		case "CacheDirectory":
			kind = "cache-directory"
		case "LogsDirectory":
			kind = "logs-directory"
		case "RuntimeDirectory":
			kind = "runtime-directory"
		case "User":
			account.user, account.userPath = value, name
		case "Group":
			account.group, account.groupPath = value, name
		case "DynamicUser":
			switch strings.ToLower(value) {
			case "1", "yes", "y", "true", "t", "on":
				account.dynamic = true
			case "0", "no", "n", "false", "f", "off":
				account.dynamic = false
			default:
				i.reject("systemd account", name, "invalid DynamicUser value %q. Use yes or no", value)
			}
		case "SupplementaryGroups":
			if value == "" {
				account.supplementary = nil
			}
			for _, group := range strings.Fields(value) {
				if account.supplementary == nil {
					account.supplementary = make(map[string]string)
				}
				account.supplementary[unquoteUnitWord(group)] = name
			}
		case "ConfigurationDirectory":
			if value != "" {
				i.reject("immutable /etc", name, "%s writes under /etc. Put fixed configuration in the confext", key)
			}
		}
		if kind == "" {
			continue
		}
		for _, directory := range strings.Fields(value) {
			i.claim(name, extensionfacts.Claim{Kind: kind, Name: unquoteUnitWord(directory)}, i.target.Policy.ReservedStateDirectoryNames)
		}
	}
	if pending.Len() != 0 {
		i.reject("systemd unit", name, "unfinished continuation. Complete the directive")
	}
}

func unquoteUnitWord(word string) string {
	if len(word) > 1 && (word[0] == '\'' || word[0] == '"') && word[0] == word[len(word)-1] {
		return word[1 : len(word)-1]
	}
	return word
}

type unitAccount struct {
	dynamic          bool
	user, userPath   string
	group, groupPath string
	supplementary    map[string]string
}

func (i *inspector) accounts() {
	for _, unit := range slices.Sorted(maps.Keys(i.unitAccounts)) {
		account := i.unitAccounts[unit]
		if account.user != "" && !account.dynamic {
			i.reject("systemd account", account.userPath, "User=%s needs a static account. Use DynamicUser=yes", account.user)
		}
		if account.group != "" && !account.dynamic && !i.baseGroup(account.group) {
			i.reject("systemd account", account.groupPath, "Group=%s is not provided by the target. Use a listed base group or DynamicUser=yes", account.group)
		}
		for _, group := range slices.Sorted(maps.Keys(account.supplementary)) {
			if !i.baseGroup(group) {
				i.reject("systemd account", account.supplementary[group], "SupplementaryGroups=%s is not provided by the target. Use a listed base group", group)
			}
		}
	}
}

// baseGroup reports whether the target base provides group. Target facts that
// list no groups cannot answer.
func (i *inspector) baseGroup(group string) bool {
	if len(i.target.BaseGroups) == 0 {
		i.lacks("base groups")
	}
	return slices.Contains(i.target.BaseGroups, group)
}

func (i *inspector) claim(path string, claim extensionfacts.Claim, reserved []string) {
	if err := validateClaim(claim); err != nil {
		i.reject("claim", path, "%v. Use a literal, valid name", err)
		return
	}
	if slices.Contains(reserved, claim.Name) {
		i.reject("reserved claim", path, "%s/%s is reserved by the target. Use an unused name", claim.Kind, claim.Name)
	}
	if _, exists := i.claims[claim]; !exists {
		i.claims[claim] = path
	}
}
