// Package extensionrecord owns the names of an extension's images and private
// prefix, and the contents of systemd extension release records.
package extensionrecord

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/katl/internal/systemdtext"
)

type Class string

const (
	Sysext      Class = "sysext"
	Confext     Class = "confext"
	SysextRole        = "systemd-sysext"
	ConfextRole       = "systemd-confext"

	ConfextReleaseDirectory = "etc/extension-release.d"

	// PrefixRoot holds the private prefix of every extension.
	PrefixRoot = "opt/katl"
)

// Prefix returns the root-relative directory that holds an extension's
// programs, libraries, data and license texts.
func Prefix(id string) string { return PrefixRoot + "/" + id }

// ClassOf returns the class whose hierarchies hold a root-relative path:
// systemd merges /usr and /opt from a sysext and /etc from a confext. No class
// holds a path outside them.
func ClassOf(name string) (Class, bool) {
	switch top, _, _ := strings.Cut(name, "/"); top {
	case "usr", "opt":
		return Sysext, true
	case "etc":
		return Confext, true
	default:
		return "", false
	}
}

// PayloadClass maps a system extension bundle payload role to its image class.
func PayloadClass(role string) (Class, bool) {
	switch role {
	case SysextRole:
		return Sysext, true
	case ConfextRole:
		return Confext, true
	default:
		return "", false
	}
}

func Path(class Class, image string) (string, error) {
	if !safeName(image) {
		return "", fmt.Errorf("extension image name %q must be a safe basename", image)
	}
	const filePrefix = "/extension-release."
	switch class {
	case Sysext:
		return "usr/lib/extension-release.d" + filePrefix + image, nil
	case Confext:
		return ConfextReleaseDirectory + filePrefix + image, nil
	default:
		return "", fmt.Errorf("unknown extension image class %q", class)
	}
}

func ImageName(fileName string) (string, error) {
	name, ok := strings.CutSuffix(fileName, ".raw")
	if !ok || !safeName(name) {
		return "", fmt.Errorf("extension activation filename must be a safe .raw image name")
	}
	return name, nil
}

func safeName(name string) bool {
	return name != "" && name != "." && name != ".." && path.Base(name) == name &&
		!strings.ContainsAny(name, "\\\x00") && strings.TrimSpace(name) == name
}

// GeneratedConfext returns the release record of the confext that Katl
// generates. The boot check compares every field with the merged record, and on
// a host upgrade the confext it reads was rendered by the release being
// upgraded from: adding, removing or renaming a field rejects every candidate
// written by a release that does not agree.
func GeneratedConfext(id, versionID string, level int) Record {
	return Record{ID: id, VersionID: versionID, ConfextLevel: strconv.Itoa(level)}
}

func Architecture(katl string) (string, error) {
	switch katl {
	case "x86_64":
		return "x86-64", nil
	case "aarch64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported extension architecture %q", katl)
	}
}

type Field string

const (
	ID           Field = "ID"
	VersionID    Field = "VERSION_ID"
	SysextLevel  Field = "SYSEXT_LEVEL"
	SysextScope  Field = "SYSEXT_SCOPE"
	ConfextLevel Field = "CONFEXT_LEVEL"
	ConfextScope Field = "CONFEXT_SCOPE"
	Arch         Field = "ARCHITECTURE"
	ExtensionABI Field = "KATL_EXTENSION_ABI"

	KatlOS = "katlos"
	Any    = "_any"
)

var fields = [...]Field{ID, VersionID, SysextLevel, SysextScope, ConfextLevel, ConfextScope, Arch, ExtensionABI}

type Record map[Field]string

func Parse(data []byte) (Record, error) {
	return parse(data, false)
}

// ParseAll retains the complete release record for comparison with the
// record the image supplies after activation.
func ParseAll(data []byte) (Record, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("release record must be UTF-8")
	}
	return parse(data, true)
}

func parse(data []byte, all bool) (Record, error) {
	values := Record{}
	for line := range systemdtext.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		field := Field(key)
		if all {
			field = Field(strings.TrimSpace(key))
		}
		if !ok || field == "" || !all && !slices.Contains(fields[:], field) {
			continue
		}
		value, err := releaseValue(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		values[field] = value
	}
	return values, nil
}

// CheckV3 compares a record with the fields required by ADR-020, Images and
// release records. Single-line assignments keep systemd and inspection on
// the same input even when a malformed record attempts line continuation.
func CheckV3(data []byte, want Record) error {
	var failures []error
	seen := make(map[Field]bool, len(want))
	if strings.ContainsRune(string(data), 0) {
		failures = append(failures, fmt.Errorf("NUL in release record"))
	}
	for line := range systemdtext.Lines(string(data)) {
		line = strings.Trim(line, " \t\r")
		if strings.HasSuffix(line, "\\") {
			failures = append(failures, fmt.Errorf("line continuation is forbidden"))
		}
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		field := Field(key)
		expected, known := want[field]
		if !ok || !known {
			failures = append(failures, fmt.Errorf("unexpected release assignment %q", key))
			continue
		}
		if seen[field] {
			failures = append(failures, fmt.Errorf("duplicate assignment %s", field))
		}
		seen[field] = true
		value, err := releaseValue(strings.Trim(value, " \t\r"))
		if err != nil || value != expected {
			failures = append(failures, fmt.Errorf("%s must be %q", field, expected))
		}
	}
	for _, field := range fields {
		if value, expected := want[field]; expected && !seen[field] {
			failures = append(failures, fmt.Errorf("missing %s=%s", field, value))
		}
	}
	return errors.Join(failures...)
}

func (r Record) Render() ([]byte, error) {
	for field := range r {
		if !slices.Contains(fields[:], field) {
			return nil, fmt.Errorf("unknown release field %q", field)
		}
	}
	var data strings.Builder
	for _, field := range fields {
		value, ok := r[field]
		if !ok {
			continue
		}
		if value == "" || strings.ContainsAny(value, "\n\r\x00\"'") ||
			((field == ID || field == VersionID) && strings.ContainsFunc(value, unicode.IsSpace)) {
			return nil, fmt.Errorf("invalid %s release value %q", field, value)
		}
		fmt.Fprintf(&data, "%s=%s\n", field, value)
	}
	rendered := []byte(data.String())
	parsed, err := Parse(rendered)
	if err != nil {
		return nil, err
	}
	for field, value := range r {
		if parsed[field] != value {
			return nil, fmt.Errorf("invalid %s release value %q", field, value)
		}
	}
	return rendered, nil
}

type Host struct {
	Version          string
	RuntimeInterface string
	Architecture     string // In release record spelling.
}

func (r Record) MatchSysext(host Host) error {
	if id := r[ID]; id != Any {
		if id != KatlOS {
			return fmt.Errorf("targets OS %q, not KatlOS", id)
		}
		if level, exists := r[SysextLevel]; exists {
			if level != host.RuntimeInterface {
				return fmt.Errorf("targets runtime interface %q, not %q", level, host.RuntimeInterface)
			}
		} else if r[VersionID] == "" || r[VersionID] != host.Version {
			return fmt.Errorf("VERSION_ID does not match target KatlOS %q", host.Version)
		}
	}
	if value := r[Arch]; value != "" && value != Any && value != host.Architecture {
		return fmt.Errorf("architecture %q does not match target %q", value, host.Architecture)
	}
	if scope, exists := r[SysextScope]; exists && !slices.Contains(strings.Fields(scope), "system") {
		return fmt.Errorf("is not available in the system scope")
	}
	return nil
}

func V3Sysext(runtimeInterface, architecture, abi string) Record {
	return Record{ID: KatlOS, SysextLevel: runtimeInterface, SysextScope: "system", Arch: architecture, ExtensionABI: abi}
}

func V3Confext(architecture, abi string) Record {
	return Record{ID: KatlOS, ConfextLevel: "1", ConfextScope: "system", Arch: architecture, ExtensionABI: abi}
}

// os-release permits quoted assignments and shell-style escapes, but neither
// expansion nor concatenated quoted strings. Never execute metadata as shell.
func releaseValue(value string) (string, error) {
	var result strings.Builder
	var quote byte
	if len(value) > 0 && (value[0] == '\'' || value[0] == '"') {
		quote, value = value[0], value[1:]
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if quote != 0 && c == quote {
			if strings.TrimSpace(value[i+1:]) != "" {
				return "", fmt.Errorf("concatenated release values are unsupported")
			}
			return result.String(), nil
		}
		if c == '\\' && quote != '\'' {
			if i+1 == len(value) {
				return "", fmt.Errorf("unterminated release escape")
			}
			if quote == 0 || strings.ContainsRune("$`\"\\", rune(value[i+1])) {
				i++
				c = value[i]
			}
		} else if quote == 0 && (c == '\'' || c == '"') {
			return "", fmt.Errorf("concatenated release values are unsupported")
		}
		result.WriteByte(c)
	}
	if quote != 0 {
		return "", fmt.Errorf("unterminated release quote")
	}
	return result.String(), nil
}
