package configapply

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// Sources of a containerd drop-in that the operator names.
const (
	hostConfigurationSource = "host configuration"
	nodeConfigurationSource = "node configuration"
)

// ContainerdDropIn is one file that containerd imports on the candidate node.
type ContainerdDropIn struct {
	Path string
	// Source is `extension "<repository>"`, "host configuration" or "node
	// configuration".
	Source  string
	Content []byte
	// Extension marks an extension's file, whose handlers are reported.
	Extension bool
	// Replaced marks an extension's file that an operator file at the same path
	// replaces. It sets nothing, and its handlers are still the extension's.
	Replaced bool
}

// RuntimeField is one file's setting of one field of a containerd runtime
// handler.
type RuntimeField struct {
	Handler string `json:"handler"`
	// Field is the dotted path of the field within the handler table.
	Field string `json:"field"`
	// Value is the value as JSON.
	Value  string `json:"value"`
	Source string `json:"source"`
	// OverriddenBy is the source and file name that set the field later. It is
	// empty for the setting that takes effect.
	OverriddenBy string `json:"overriddenBy,omitempty"`
}

// ContainerdRuntimes returns the settings of the handlers that an extension
// defines, as containerd merges the drop-ins: in file-name order, tables
// recursively, and every other value, including false, "" and an empty array,
// replaced whole. plugin is the target's CRI runtime plugin.
func ContainerdRuntimes(plugin string, files []ContainerdDropIn) ([]RuntimeField, error) {
	files = slices.Clone(files)
	slices.SortStableFunc(files, func(a, b ContainerdDropIn) int { return strings.Compare(path.Base(a.Path), path.Base(b.Path)) })

	tables := make([]map[string]map[string]any, len(files))
	defined := map[string]bool{}
	for i, file := range files {
		config, _, err := targetfacts.DecodeContainerdConfig(file.Content)
		if err != nil && !errors.Is(err, targetfacts.ErrNoContainerdVersion) {
			return nil, fmt.Errorf("%s file %s: %w", file.Source, file.Path, err)
		}
		tables[i] = runtimeTables(config, plugin)
		if file.Extension {
			for handler := range tables[i] {
				defined[handler] = true
			}
		}
	}

	var fields []RuntimeField
	for _, handler := range slices.Sorted(maps.Keys(defined)) {
		var settings []RuntimeField
		var from []int
		for i, file := range files {
			if file.Replaced {
				continue
			}
			leaves := map[string]any{}
			flattenTable(leaves, "", tables[i][handler])
			for _, field := range slices.Sorted(maps.Keys(leaves)) {
				value, err := jsonValue(leaves[field])
				if err != nil {
					return nil, fmt.Errorf("%s file %s: handler %q field %s: %w", file.Source, file.Path, handler, field, err)
				}
				for earlier := range settings {
					if from[earlier] != i && sameSetting(settings[earlier].Field, field) {
						settings[earlier].OverriddenBy = file.Source + " " + path.Base(file.Path)
					}
				}
				settings = append(settings, RuntimeField{Handler: handler, Field: field, Value: value, Source: file.Source})
				from = append(from, i)
			}
		}
		slices.SortStableFunc(settings, func(a, b RuntimeField) int { return cmp.Compare(a.Field, b.Field) })
		fields = append(fields, settings...)
	}
	return fields, nil
}

// runtimeTables returns the handler tables that config sets under plugin.
func runtimeTables(config map[string]any, plugin string) map[string]map[string]any {
	table := config
	for _, key := range []string{"plugins", plugin, "containerd", "runtimes"} {
		table, _ = table[key].(map[string]any)
	}
	handlers := map[string]map[string]any{}
	for name, value := range table {
		if handler, ok := value.(map[string]any); ok {
			handlers[name] = handler
		}
	}
	return handlers
}

func flattenTable(leaves map[string]any, prefix string, table map[string]any) {
	for key, value := range table {
		if strings.ContainsAny(key, `."`) {
			key = strconv.Quote(key)
		}
		if nested, ok := value.(map[string]any); ok {
			flattenTable(leaves, prefix+key+".", nested)
			continue
		}
		leaves[prefix+key] = value
	}
}

// sameSetting reports whether setting one field replaces the other: they are
// one field, or a value replaces the table that holds the other.
func sameSetting(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
}

func jsonValue(value any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// containerdRuntimeReport gathers the drop-ins of a candidate from the records
// of its extensions and the files that the operator names, and returns the
// effective handlers with what the report cannot cover. replaced is what
// CheckPaths found that operator files replace.
func containerdRuntimeReport(candidate SystemExtensionPaths, facts targetfacts.Facts, replaced []systemextensionbundle.PathReplacement) ([]RuntimeField, []string, error) {
	plugin := facts.Interfaces.ContainerdRuntimePlugin
	records := generation.ExtensionRecords{Extensions: candidate.Records}
	var files []ContainerdDropIn
	for _, selection := range candidate.Node.SystemExtensions {
		if selection.State == manifest.SystemExtensionAbsent {
			continue
		}
		entry, found := records.Lookup(systemextensionbundle.SelectionBinding(selection))
		if !found {
			continue
		}
		owner := fmt.Sprintf("system extension %q", selection.Repository())
		for _, hooked := range entry.Record.HookedFiles {
			name := "/" + hooked.Path
			if len(hooked.Content) == 0 || !targetfacts.ContainerdImports(name) {
				continue
			}
			files = append(files, ContainerdDropIn{
				Path: name, Source: fmt.Sprintf("extension %q", selection.Repository()), Content: hooked.Content, Extension: true,
				Replaced: slices.ContainsFunc(replaced, func(r systemextensionbundle.PathReplacement) bool {
					return r.Owner == owner && r.Path == hooked.Path
				}),
			})
		}
	}
	if len(files) == 0 || plugin == "" {
		return nil, nil, nil
	}

	var warnings []string
	add := func(name, source, origin string, content []byte) {
		if !targetfacts.ContainerdImports(name) {
			return
		}
		_, version, err := targetfacts.DecodeContainerdConfig(content)
		if err != nil && !errors.Is(err, targetfacts.ErrNoContainerdVersion) {
			warnings = append(warnings, fmt.Sprintf("%s file %s cannot be parsed, so containerd will not start and the containerd handler report omits the file: %v", origin, name, err))
			return
		}
		if want := facts.Interfaces.ContainerdConfig; want > 0 && version != want {
			warnings = append(warnings, fmt.Sprintf("%s file %s does not state containerd configuration version %d, so the containerd handler report may omit fields that containerd migrates from it", origin, name, want))
		}
		files = append(files, ContainerdDropIn{Path: name, Source: source, Content: content})
	}
	for _, file := range candidate.Node.OperatorFiles() {
		// A file without content is refused before it reaches a node.
		if file.Content == nil {
			continue
		}
		source := nodeConfigurationSource
		if file.HostConfiguration {
			source = hostConfigurationSource
		}
		add(file.Path, source, file.Origin, []byte(*file.Content))
	}
	for _, file := range candidate.UnsafeEtc {
		add(file.Path, nodeConfigurationSource, nodeConfigurationSource, []byte(file.Content))
	}
	fields, err := ContainerdRuntimes(plugin, files)
	return fields, warnings, err
}
