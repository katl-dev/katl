package systemextensionbundle

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/extensionfacts"
	"github.com/katl-dev/katl/internal/extensionimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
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
		i.claim(name, extensionfacts.Claim{Kind: "containerd.runtime", Name: handler})
		i.handlers = append(i.handlers, runtimeHandler{path: name, name: handler, table: handlers[handler]})
	}
}

type runtimeHandler struct {
	path, name string
	table      map[string]any
}

// ADR-020, Integration hooks. It runs after every image is read, because a
// handler in the confext names programs of the sysext.
func (i *inspector) runtimeHandlers() {
	for _, handler := range i.handlers {
		for _, key := range slices.Sorted(maps.Keys(handler.table)) {
			// containerd matches these keys without regard to case.
			for _, canonical := range []string{"runtime_type", "runtime_path"} {
				if key != canonical && strings.EqualFold(key, canonical) {
					i.reject("containerd.runtime", handler.path, "handler %q: containerd reads %q as %s. Write %s", handler.name, key, canonical, canonical)
				}
			}
		}

		runtimeType, _ := handler.table["runtime_type"].(string)
		shim, ok := shimProgram(runtimeType)
		switch {
		case !ok:
			i.reject("containerd.runtime", handler.path, "handler %q: runtime_type %q names no shim. Set it to a name such as io.containerd.<name>.v2", handler.name, runtimeType)
		case i.sysext[commandDirectory+"/"+shim].Type == extensionimage.TypeSymlink:
		case len(i.target.BasePaths) == 0:
			i.lacks("base path inventory")
			fallthrough
		case !i.target.HasProgram(shim):
			i.reject("containerd.runtime", handler.path, "handler %q needs %s, which neither this image nor the target provides. Link %s/%s to the shim under %q", handler.name, shim, commandDirectory, shim, i.prefix())
		}

		if value, set := handler.table["runtime_path"]; set {
			if file, ok := value.(string); !ok || !i.privateProgram(file) {
				i.reject("containerd.runtime", handler.path, "handler %q: runtime_path %q is not an executable file of this image. Name one under %q", handler.name, value, i.prefix())
			}
		}
	}
}

// shimProgram returns the program that containerd looks for on its search path
// for a runtime type: the shim named after the type's last two fields.
func shimProgram(runtimeType string) (string, bool) {
	fields := strings.Split(runtimeType, ".")
	if len(fields) < 2 || fields[0] == "" || strings.Contains(runtimeType, "/") {
		return "", false
	}
	return "containerd-shim-" + fields[len(fields)-2] + "-" + fields[len(fields)-1], true
}

// privateProgram reports whether name is the path of an executable file under
// the private prefix.
func (i *inspector) privateProgram(name string) bool {
	rest, ok := strings.CutPrefix(name, i.prefix()+"/")
	if !ok || path.Clean(name) != name {
		return false
	}
	target, ok := resolveWithin(i.prefix(), rest, 0, i.sysext)
	return ok && executable(i.sysext[target])
}

// ADR-020, Users, state, configuration and units. An extension's unit may name
// a protected unit only where that cannot act on it. These are the other
// directives that systemd types as unit references, with its former spellings
// and the [Install] keys that enablement follows.
var refusingUnitReferences = map[string]bool{
	"BindTo": true, "BindsTo": true, "Conflicts": true, "JoinsNamespaceOf": true,
	"OnFailure": true, "OnSuccess": true, "PropagateReloadFrom": true, "PropagateReloadTo": true,
	"PropagatesReloadTo": true, "PropagatesStopTo": true, "ReloadPropagatedFrom": true,
	"Requires": true, "RequiresOverridable": true, "Service": true, "Slice": true, "Sockets": true, "StopPropagatedFrom": true,
	"Unit": true, "Upholds": true, "WantedBy": true, "Wants": true,
}

// unitReference judges one directive in any section. systemd expands specifiers
// and quotes in some of these, so only literal names can be judged.
func (i *inspector) unitReference(unit, key, value string) {
	switch key {
	case "Alias", "Also", "RequiredBy", "UpheldBy":
		if value != "" {
			i.reject("systemd unit", unit, "%s= is not supported in an extension's unit. Remove it; the selection decides which units are enabled and a unit has one name", key)
		}
		return
	}
	if !refusingUnitReferences[key] {
		return
	}
	// systemd also drops backslashes from the names in Sockets=. Elsewhere it
	// keeps them, and escaped unit names need them.
	unjudged := `%"'`
	if key == "Sockets" {
		unjudged += `\`
	}
	for word := range strings.FieldsSeq(value) {
		if i.exhausted(unit) {
			return
		}
		switch {
		case strings.ContainsAny(word, unjudged):
			i.reject("systemd unit", unit, "%s= has the word %q, which cannot be judged. Write the unit name literally", key, word)
		case manifest.ProtectedSystemdUnit(word):
			i.reject("systemd unit", unit, "%s= names %s, which KatlOS protects. Order the unit with After= or Before=, follow it with PartOf= or Requisite=, or remove the name", key, word)
		}
	}
}

// Inspect the unit relations and the directives that claim directories on the
// host from the unit and each of its own drop-ins. Lines are joined as systemd
// joins them, so that no directive hides in the text of another.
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
	bom := false
	for line := range systemdtext.Lines(string(data)) {
		text := strings.TrimLeft(line, " \t\r")
		if strings.HasPrefix(text, "#") || strings.HasPrefix(text, ";") {
			continue
		}
		// systemd drops one byte order mark, from the first line that has one.
		if !bom {
			line, bom = strings.CutPrefix(line, "\ufeff")
		}
		// An odd number of backslashes at the very end continues the line. A
		// blank line therefore ends a continuation.
		if (len(line)-len(strings.TrimRight(line, `\`)))%2 == 1 {
			pending.WriteString(line[:len(line)-1])
			pending.WriteByte(' ')
			continue
		}
		if pending.Len() != 0 {
			pending.WriteString(line)
			line = pending.String()
			pending.Reset()
		}
		line = strings.Trim(line, " \t\r")
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key, value = strings.Trim(key, " \t\r"), strings.Trim(value, " \t\r")
		i.unitReference(name, key, value)
		if section == "Unit" && key == "Conflicts" {
			for _, word := range strings.Fields(value) {
				if i.conflicts[word] == nil {
					i.conflicts[word] = map[string]string{}
				}
				i.conflicts[word][path.Base(unit)] = name
			}
		}
		if section != "Service" && section != "Socket" && section != "Mount" && section != "Swap" {
			continue
		}
		if strings.HasPrefix(key, "Exec") {
			i.execSetting(name, key, value)
			continue
		}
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
			i.claim(name, extensionfacts.Claim{Kind: kind, Name: unquoteUnitWord(directory)})
		}
	}
	if pending.Len() != 0 {
		i.reject("systemd unit", name, "unfinished continuation. Complete the directive")
	}
}

// ADR-020, Replacing a base service. The claim is declared, never derived, and
// holds only beside a Conflicts= on the unit, so that systemd excludes the two
// from each other whatever Katl does.
func (i *inspector) replacements(declared []extensionfacts.Claim) {
	for _, claim := range declared {
		if claim.Kind != extensionfacts.ReplacesUnitClaim {
			continue
		}
		units := slices.Sorted(maps.Keys(i.conflicts[claim.Name]))
		switch {
		case len(units) == 0:
			i.reject("claim", "manifest.claims", "claim %s/%s needs a unit of the image with Conflicts=%s in [Unit]. Add it, or remove the claim", claim.Kind, claim.Name, claim.Name)
		case len(units) > 1:
			i.reject("claim", "manifest.claims", "claim %s/%s has units %s with Conflicts=%s. Exactly one unit replaces it; remove Conflicts= from the others", claim.Kind, claim.Name, strings.Join(units, ", "), claim.Name)
		case !strings.HasSuffix(units[0], ".service") || strings.Contains(units[0], "@"):
			i.reject("claim", "manifest.claims", "claim %s/%s is replaced by %s, which is not a service with a concrete name. Put Conflicts= in a .service unit", claim.Kind, claim.Name, units[0])
		default:
			i.replacers[claim.Name] = units[0]
			i.claim(i.conflicts[claim.Name][units[0]], claim)
		}
	}
}

// ADR-020, Named entries. A unit names its image's programs by their paths
// under the prefix, never through a command entry, whose location may change.
func (i *inspector) execSetting(unit, key, value string) {
	program := true // The next word starts a command.
	for word := range strings.FieldsSeq(value) {
		if i.exhausted(unit) {
			return
		}
		if word == ";" {
			program = true
			continue
		}
		word = strings.Trim(word, `"'`)
		var name string
		if program {
			word = strings.Trim(strings.TrimLeft(word, "@-:+!|"), `"'`)
			// systemd finds a bare program name on its search path.
			if !strings.Contains(word, "/") {
				name = word
			}
			program = false
		}
		if _, argument, found := strings.Cut(word, "="); found && strings.HasPrefix(argument, "/") {
			word = argument
		}
		if path.IsAbs(word) {
			switch dir, base := path.Split(path.Clean(word)); dir {
			case "/usr/bin/", "/bin/", "/usr/sbin/", "/sbin/":
				name = base
			}
		}
		if entry, own := i.sysext[commandDirectory+"/"+name]; own && name != "" {
			want := i.prefix()
			if entry.Type == extensionimage.TypeSymlink && !path.IsAbs(entry.Link) {
				want = path.Join(commandDirectory, entry.Link)
			}
			i.reject("systemd unit", unit, "%s names the command entry %q. Name the program by its path under the prefix, %q", key, name, want)
		}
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
		// A unit without User= runs as root, so naming root adds nothing.
		if account.user != "" && account.user != "root" && !account.dynamic {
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

func (i *inspector) claim(path string, claim extensionfacts.Claim) {
	if err := validateClaim(claim); err != nil {
		i.reject("claim", path, "%v. Use a literal, valid name", err)
		return
	}
	if slices.Contains(reservedNames(i.target.Policy, claim.Kind), claim.Name) {
		i.reject("reserved claim", path, "%s/%s is reserved by the target. Use an unused name", claim.Kind, claim.Name)
	}
	if _, exists := i.claims[claim]; !exists {
		i.claims[claim] = path
	}
}
