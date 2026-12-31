package generation

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/flavour"

	"github.com/katl-dev/katl/internal/nodeidentity"
	"github.com/katl-dev/katl/internal/persistedrecord"
)

// UKIDirectory keeps generation-parameterized images outside systemd-boot's
// standalone UKI discovery directory. Loader entries supply their root and generation.
const UKIDirectory = "/efi/EFI/katl"

// HostUpgradeEntryPath is the loader entry of a host-upgrade candidate. It is
// known before the candidate's records are, so that an interrupted upgrade's
// entry can be removed without them.
func HostUpgradeEntryPath(generationID string) string {
	return "loader/entries/katl-" + generationID + ".conf"
}

// unorderedSortKey is the sort key of an entry that carries no boot order.
// systemd-boot ranks entries that share a sort key by comparing their version
// strings, and that comparison puts a release candidate above its final.
const unorderedSortKey = "katl"

type LoaderRequest struct {
	Record    Record
	MachineID string
	Title     string
}

type LoaderEntry struct {
	Name    string
	Content string
}

// RenderEntry renders a generation's boot entry as WriteEntry writes it.
func RenderEntry(request LoaderRequest) (LoaderEntry, error) {
	entry, err := renderPrebootEntry(request)
	if err != nil {
		return LoaderEntry{}, err
	}
	entry.Content = orderEntry(entry.Content, request.Record.CreatedAt)
	return entry, nil
}

// renderPrebootEntry renders the form of an entry that the two releases of a
// host upgrade must agree on. It carries no boot order, because the target
// release compares it byte for byte with the source's, and the two may order
// entries differently or not at all.
func renderPrebootEntry(request LoaderRequest) (LoaderEntry, error) {
	record := request.Record
	generationID, err := cleanSegment("generation id", record.GenerationID)
	if err != nil {
		return LoaderEntry{}, err
	}
	runtimeVersion, err := cleanToken("runtime version", record.RuntimeVersion)
	if err != nil {
		return LoaderEntry{}, err
	}
	rootSlot, err := cleanToken("root slot", record.Root.Slot)
	if err != nil {
		return LoaderEntry{}, err
	}
	rootUUID, err := cleanToken("root partition UUID", record.Root.PartitionUUID)
	if err != nil {
		return LoaderEntry{}, err
	}
	ukiPath, err := cleanUKIPath(record.Boot.UKIPath)
	if err != nil {
		return LoaderEntry{}, err
	}
	machineID, err := nodeidentity.ParseMachineID(request.MachineID)
	if err != nil {
		return LoaderEntry{}, err
	}
	options, err := entryOptions(record, machineID, generationID, rootSlot, rootUUID)
	if err != nil {
		return LoaderEntry{}, err
	}

	title, err := cleanTitle(request.Title)
	if err != nil {
		return LoaderEntry{}, err
	}
	if title == "" {
		title = "KatlOS" + flavour.Suffix(record.Root.Flavour) + " " + runtimeVersion + " (" + record.CreatedAt.UTC().Format("Jan 02 15:04:05") + ")"
	}
	content := strings.Join([]string{
		"title " + title,
		"version " + runtimeVersion,
		"sort-key " + unorderedSortKey,
		"machine-id " + machineID,
		"efi " + entryPath(ukiPath),
		"options " + strings.Join(options, " "),
		"",
	}, "\n")

	return LoaderEntry{
		Name:    "katl-" + generationID + ".conf",
		Content: content,
	}, nil
}

func WriteEntry(root string, request LoaderRequest) (string, error) {
	entry, err := RenderEntry(request)
	if err != nil {
		return "", err
	}
	return writeEntry(root, entry)
}

// StagePrebootEntry writes the form of an entry that the target release of a
// host upgrade checks with MatchPrebootEntry. root is a private view of the
// ESP, never the ESP that boots.
func StagePrebootEntry(root string, request LoaderRequest) error {
	entry, err := renderPrebootEntry(request)
	if err != nil {
		return err
	}
	_, err = writeEntry(root, entry)
	return err
}

// MatchPrebootEntry reports whether the source release staged the entry this
// release expects for the generation.
func MatchPrebootEntry(root string, request LoaderRequest) (bool, error) {
	entry, err := renderPrebootEntry(request)
	if err != nil {
		return false, err
	}
	staged, err := os.ReadFile(filepath.Join(root, "loader", "entries", entry.Name))
	if err != nil {
		return false, fmt.Errorf("read staged loader entry: %w", err)
	}
	return string(staged) == entry.Content, nil
}

func writeEntry(root string, entry LoaderEntry) (string, error) {
	path := filepath.Join(root, "loader", "entries", entry.Name)
	// The entry must be durable before any EFI variable or selection names it;
	// otherwise a power loss leaves firmware pointing at a missing entry.
	if err := persistedrecord.WriteFileAtomic(path, []byte(entry.Content), 0o644); err != nil {
		return "", fmt.Errorf("write loader entry: %w", err)
	}
	return path, nil
}

// orderedSortKey ranks a generation in the boot menu and in systemd-boot's
// fallback, newest first, which is the order inspect lists generations in.
// systemd-boot sorts keys in ascending byte order, so the key counts down.
//
// Every ordered key also sorts after unorderedSortKey. A release that does not
// order entries writes them only while it runs, so after a rollback to one its
// entries are the newest and belong above the ordered ones.
func orderedSortKey(createdAt time.Time) string {
	since := int64(0)
	if createdAt.After(time.Unix(0, 0)) {
		since = createdAt.UnixNano()
	}
	return fmt.Sprintf("%s-%019d", unorderedSortKey, math.MaxInt64-since)
}

// orderEntry gives an unordered entry its boot order. Only the sort-key line
// changes.
func orderEntry(content string, createdAt time.Time) string {
	return strings.Replace(content, "\nsort-key "+unorderedSortKey+"\n", "\nsort-key "+orderedSortKey(createdAt)+"\n", 1)
}

// orderEntries orders the entries on the node that carry no boot order: those
// written before an upgrade, or by an older release after a rollback.
func orderEntries(root string) error {
	dir := rootedPathUnchecked(root, loaderEntriesDir)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, file := range files {
		name := file.Name()
		stem, _, _ := strings.Cut(strings.TrimSuffix(name, ".conf"), "+")
		id, katl := strings.CutPrefix(stem, "katl-")
		if !katl || !strings.HasSuffix(name, ".conf") {
			continue
		}
		path := filepath.Join(dir, name)
		content, err := os.ReadFile(path)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !strings.Contains(string(content), "\nsort-key "+unorderedSortKey+"\n") {
			continue
		}
		spec, _, err := ReadGeneration(root, id)
		if err != nil {
			failures = append(failures, fmt.Errorf("order loader entry %s: %w", name, err))
			continue
		}
		if !isLoaderEntryFile(spec.Boot.LoaderEntryPath, name) {
			continue
		}
		if err := persistedrecord.WriteFileAtomic(path, []byte(orderEntry(string(content), spec.CreatedAt)), 0o644); err != nil {
			failures = append(failures, fmt.Errorf("order loader entry %s: %w", name, err))
		}
	}
	return errors.Join(failures...)
}

func entryOptions(record Record, machineID string, generationID string, rootSlot string, rootUUID string) ([]string, error) {
	root := "root=PARTUUID=" + rootUUID
	machine := "systemd.machine_id=" + machineID
	generation := "katl.generation=" + generationID
	slot := "katl.root-slot=" + rootSlot
	gptAuto := "systemd.gpt_auto=no"
	base := []string{root, "rootfstype=squashfs", "ro", "systemd.gpt_auto=no", machine, generation, slot}
	extra := make([]string, 0, len(record.KernelCommandLine))
	for _, option := range record.KernelCommandLine {
		option, err := cleanOption(option)
		if err != nil {
			return nil, err
		}
		if option == "" {
			continue
		}
		switch {
		case strings.HasPrefix(option, "root="):
			if option != root {
				return nil, fmt.Errorf("loader root option %q does not match selected root PARTUUID", option)
			}
		case strings.HasPrefix(option, "rootfstype="):
			if option != "rootfstype=squashfs" {
				return nil, fmt.Errorf("loader rootfstype option %q is unsupported", option)
			}
		case option == "ro":
		case option == "rw":
			return nil, fmt.Errorf("loader option rw is unsupported")
		case strings.HasPrefix(option, "systemd.gpt_auto="):
			if option != gptAuto {
				return nil, fmt.Errorf("loader systemd.gpt_auto option %q is unsupported", option)
			}
		case strings.HasPrefix(option, "systemd.machine_id="):
			if option != machine {
				return nil, fmt.Errorf("loader machine-id option does not match install machine-id")
			}
		case strings.HasPrefix(option, "katl.generation="):
			if option != generation {
				return nil, fmt.Errorf("loader generation option does not match generation metadata")
			}
		case strings.HasPrefix(option, "katl.root-slot="):
			if option != slot {
				return nil, fmt.Errorf("loader root-slot option does not match generation metadata")
			}
		default:
			extra = append(extra, option)
		}
	}
	return append(base, extra...), nil
}

func cleanSegment(name string, value string) (string, error) {
	value, err := cleanToken(name, value)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(value, `/\`) || value == "." || value == ".." || filepath.Clean(value) != value {
		return "", fmt.Errorf("%s %q must be a single path segment", name, value)
	}
	return value, nil
}

func cleanToken(name string, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	if strings.ContainsAny(value, " \t\n\r") {
		return "", fmt.Errorf("%s %q must not contain whitespace", name, value)
	}
	return value, nil
}

func cleanTitle(value string) (string, error) {
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, "\n\r") {
		return "", fmt.Errorf("loader title must not contain newlines")
	}
	return value, nil
}

func cleanOption(option string) (string, error) {
	option = strings.TrimSpace(option)
	if option == "" {
		return "", nil
	}
	if strings.ContainsAny(option, " \t\n\r") {
		return "", fmt.Errorf("loader option %q must not contain whitespace", option)
	}
	return option, nil
}

func cleanUKIPath(path string) (string, error) {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if path == "" {
		return "", fmt.Errorf("UKI path is required")
	}
	if strings.ContainsAny(path, " \t\n\r") {
		return "", fmt.Errorf("UKI path must not contain whitespace")
	}
	// Existing generation records retain their original paths for rollback.
	if !strings.HasPrefix(path, UKIDirectory+"/") && !strings.HasPrefix(path, "/EFI/katl/") && !strings.HasPrefix(path, "/efi/EFI/Linux/") && !strings.HasPrefix(path, "/EFI/Linux/") {
		return "", fmt.Errorf("UKI path %q must be under /EFI/katl or legacy /EFI/Linux on the ESP", path)
	}
	if strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") || filepath.Clean(path) != path {
		return "", fmt.Errorf("UKI path %q must be clean", path)
	}
	return path, nil
}

func entryPath(path string) string {
	path = filepath.ToSlash(strings.TrimSpace(path))
	if strings.HasPrefix(path, "/efi/") {
		return strings.TrimPrefix(path, "/efi")
	}
	return path
}
