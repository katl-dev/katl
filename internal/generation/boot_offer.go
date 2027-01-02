package generation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/katl/internal/persistedrecord"
)

// This file owns which retained generations systemd-boot may offer. Callers
// own what the node needs of a generation.

// withheldSuffix marks a loader entry or image that must not be booted.
// systemd-boot reads only ".conf" entries and discovers only ".efi" images, so
// a renamed file keeps its content and boot count until it is offered again.
const withheldSuffix = ".withheld"

// withheldReasonLine starts a withheld loader entry and says why.
const withheldReasonLine = "# katl-withheld: "

// standaloneUKIDirectory holds images that systemd-boot offers without a
// loader entry. Releases before 2026.10 installed generation images there.
const standaloneUKIDirectory = "/efi/EFI/Linux"

// BootConditions is what the node needs of whatever it boots.
type BootConditions struct {
	// Refusal says why a generation must not be booted, or "" when it may be.
	Refusal func(GenerationSpec) (string, error)
	// Restricted reports whether the node needs anything of a runtime. While it
	// does, an image that no offered generation boots is not discoverable.
	Restricted func() (bool, error)
}

// BootConditionsSource returns the conditions of a node that runs one
// generation and is committed to the named ones. It is called under the
// boot-state lock, so it must not read the boot selection itself.
type BootConditionsSource func(running string, committed []string) (BootConditions, error)

// WithheldGeneration is a retained generation that may not be booted.
type WithheldGeneration struct {
	GenerationID   string
	RuntimeVersion string
	Reason         string
}

// OfferPreview is what OfferBootable would take away.
type OfferPreview struct {
	// Withheld lists the generations that can boot now and could not.
	Withheld []WithheldGeneration
	// OtherReleaseRemains reports that a known-good generation of a release
	// other than the running one stays bootable.
	OtherReleaseRemains bool
}

// OfferBootable makes the boot menu and image discovery offer exactly the
// retained generations the node's conditions allow. A withheld generation keeps
// its record and files, and is offered again once it is allowed.
//
// A caller that is about to make a condition true calls this before its first
// such write, so that a power loss leaves no boot entry that cannot honour the
// node's state. The exception is a running or selected generation whose spec
// cannot be read: which image it boots is unknown, so no image is withheld.
func (m *BootMover) OfferBootable(source BootConditionsSource) error {
	var offer bootOffer
	_, err := m.moveThen(func(selection BootSelectionRecord, authority *bootMoveIntent) (*bootMoveRequest, error) {
		if authority != nil {
			return nil, m.pendingTrialError(authority, "this change")
		}
		running, err := m.runningGenerationID()
		if err != nil {
			return nil, err
		}
		if offer, err = judgeBootOffer(m.root, selection, running, source); err != nil {
			return nil, err
		}
		dropped := map[string]bool{}
		for id := range offer.refused {
			dropped[id] = true
		}
		next, err := retargetToRunning(m.root, selection, running, dropped)
		if err != nil || next == selection {
			return nil, err
		}
		return &bootMoveRequest{
			OperationID: fmt.Sprintf("withhold-%d", selection.Revision+1), ExpectedRevision: selection.Revision,
			Source: selection.DefaultGenerationID, Destination: next.DefaultGenerationID,
			Selection: next, OneShot: armedOneShot(next),
		}, nil
	}, func(bootMoveResult) error {
		return offer.apply(m.root)
	})
	return err
}

// PreviewOffer reports what OfferBootable would withhold under the conditions.
// It writes no boot entry.
func (m *BootMover) PreviewOffer(source BootConditionsSource) (OfferPreview, error) {
	var preview OfferPreview
	err := m.readWithAuthority(func(selection BootSelectionRecord, running string, _ *bootMoveIntent) error {
		offer, err := judgeBootOffer(m.root, selection, running, source)
		if err != nil {
			return err
		}
		current, _, err := ReadGeneration(m.root, running)
		if err != nil {
			return err
		}
		check := bootabilityCheck{root: m.root}
		for _, item := range offer.items {
			if check.check(item.Spec, item.Status, bootArtifacts).state != bootable {
				continue
			}
			if reason := offer.refused[item.Spec.GenerationID]; reason != "" {
				preview.Withheld = append(preview.Withheld, WithheldGeneration{
					GenerationID: item.Spec.GenerationID, RuntimeVersion: item.Spec.RuntimeVersion, Reason: reason,
				})
			} else if IsKnownGood(item.Status) && item.Spec.RuntimeVersion != current.RuntimeVersion {
				preview.OtherReleaseRemains = true
			}
		}
		return nil
	})
	return preview, err
}

type bootOffer struct {
	conditions BootConditions
	items      []ManagedGeneration
	refused    map[string]string
	// keepImages is set while the spec of a generation the node runs or has
	// selected cannot be read: which image it boots is unknown.
	keepImages bool
}

func judgeBootOffer(root string, selection BootSelectionRecord, running string, source BootConditionsSource) (bootOffer, error) {
	var committed []string
	for _, id := range []string{selection.DefaultGenerationID, selection.ActiveGenerationID, selection.TargetBootGenerationID, selection.TrialGenerationID} {
		if id != "" && !slices.Contains(committed, id) {
			committed = append(committed, id)
		}
	}
	conditions, err := source(running, committed)
	if err != nil {
		return bootOffer{}, err
	}
	items, err := readManagedGenerations(root)
	if err != nil {
		return bootOffer{}, err
	}
	offer := bootOffer{conditions: conditions, items: items, refused: map[string]string{}}
	for _, item := range items {
		id := item.Spec.GenerationID
		if item.specUnread {
			offer.keepImages = offer.keepImages || id == running || slices.Contains(committed, id)
			continue
		}
		// The running generation has booted already, and a generation recorded
		// as unavailable has no entry left to withhold.
		if id == running || item.Status.UnavailableReason != "" {
			continue
		}
		reason, err := conditions.Refusal(item.Spec)
		if err != nil {
			return bootOffer{}, fmt.Errorf("check whether generation %s may be booted: %w", id, err)
		}
		if reason != "" {
			offer.refused[id] = reason
		}
	}
	return offer, nil
}

// apply renames boot files to match the offer. Images are restored before any
// entry and withheld after every entry, so an offered entry never names a
// missing image.
func (offer bootOffer) apply(root string) error {
	booted := map[string]bool{}
	for _, item := range offer.items {
		if item.Status.UnavailableReason != "" || offer.refused[item.Spec.GenerationID] != "" {
			continue
		}
		if image := entryPath(item.Spec.Boot.UKIPath); filepath.Dir(image) == entryPath(standaloneUKIDirectory) {
			booted[filepath.Base(image)] = true
		}
	}
	dir := rootedPathUnchecked(root, standaloneUKIDirectory)
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var hide []string
	for _, file := range files {
		image, withheld := strings.CutSuffix(file.Name(), withheldSuffix)
		if lower := strings.ToLower(image); !strings.HasPrefix(lower, "katl") || !strings.HasSuffix(lower, ".efi") {
			continue
		}
		restricted := false
		if !booted[image] {
			if restricted, err = offer.conditions.Restricted(); err != nil {
				return err
			}
		}
		switch {
		case restricted && !withheld && !offer.keepImages:
			hide = append(hide, filepath.Join(dir, image))
		case !restricted && withheld:
			if err := restoreImage(filepath.Join(dir, image)); err != nil {
				return err
			}
		}
	}

	for _, item := range offer.items {
		entry := item.Spec.Boot.LoaderEntryPath
		if reason := offer.refused[item.Spec.GenerationID]; reason != "" {
			if err := withholdEntry(root, entry, reason); err != nil {
				return fmt.Errorf("withhold boot entry of generation %s: %w", item.Spec.GenerationID, err)
			}
		} else if item.Status.UnavailableReason == "" {
			if err := offerEntry(root, entry); err != nil {
				return fmt.Errorf("restore boot entry of generation %s: %w", item.Spec.GenerationID, err)
			}
		}
	}

	for _, image := range hide {
		if err := os.Rename(image, image+withheldSuffix); err != nil {
			return fmt.Errorf("withhold boot image: %w", err)
		}
		if err := persistedrecord.SyncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

func restoreImage(image string) error {
	// An image installed since this one was withheld replaces it.
	if _, err := os.Lstat(image); err == nil {
		return persistedrecord.RemoveFile(image + withheldSuffix)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(image+withheldSuffix, image); err != nil {
		return fmt.Errorf("restore boot image: %w", err)
	}
	return persistedrecord.SyncDir(filepath.Dir(image))
}

// entryFiles returns the files of the loader entry at entry, offered and
// withheld.
func entryFiles(root, entry string) ([]string, error) {
	dir := rootedPathUnchecked(root, loaderEntriesDir)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, file := range files {
		if isLoaderEntryFile(entry, file.Name()) {
			paths = append(paths, filepath.Join(dir, file.Name()))
		}
	}
	return paths, nil
}

func withholdEntry(root, entry, reason string) error {
	paths, err := entryFiles(root, entry)
	if err != nil {
		return err
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		// The offered file sorts first, and replaces the withheld one.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, body := splitWithheld(string(content))
		wanted := withheldReasonLine + strings.ReplaceAll(reason, "\n", " ") + "\n" + body
		target := strings.TrimSuffix(path, withheldSuffix) + withheldSuffix
		if target != path || wanted != string(content) {
			if err := persistedrecord.WriteFileAtomic(target, []byte(wanted), 0o644); err != nil {
				return err
			}
		}
		if target != path {
			if err := persistedrecord.RemoveFile(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func offerEntry(root, entry string) error {
	paths, err := entryFiles(root, entry)
	if err != nil {
		return err
	}
	for _, path := range paths {
		target, withheld := strings.CutSuffix(path, withheldSuffix)
		if !withheld {
			continue
		}
		if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			_, body := splitWithheld(string(content))
			if err := persistedrecord.WriteFileAtomic(target, []byte(body), 0o644); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := persistedrecord.RemoveFile(path); err != nil {
			return err
		}
	}
	return nil
}

func splitWithheld(content string) (reason, body string) {
	rest, ok := strings.CutPrefix(content, withheldReasonLine)
	if !ok {
		return "", content
	}
	reason, body, _ = strings.Cut(rest, "\n")
	return reason, body
}

// withheldReason returns why the loader entry at entry is withheld, and "" when
// it is not.
func withheldReason(root, entry string) (string, error) {
	paths, err := entryFiles(root, entry)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		if !strings.HasSuffix(path, withheldSuffix) {
			continue
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		reason, _ := splitWithheld(string(content))
		return reason, nil
	}
	return "", nil
}
