package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/katl-dev/katl/internal/releasestate"
	"github.com/katl-dev/katl/internal/releaseversion"
)

// versionCommand gives scripts the version grammar without a pattern of their
// own: "version VERSION" fails for a non-canonical version, "stable-tags
// TAG..." prints the arguments that are final release tags, in their order,
// and "bundle-name VERSION COMMIT" prints the artifact a build of the version
// at that full commit uploads.
func versionCommand(args []string, stdout io.Writer) error {
	switch {
	case len(args) == 2 && args[0] == "version":
		_, err := releaseversion.Parse(args[1])
		return err
	case args[0] == "require-candidate":
		if len(args) != 2 {
			return errors.New("usage: scripts/katl-release require-candidate VERSION")
		}
		version, err := publicationVersion(args[1])
		if err != nil {
			return err
		}
		if version.IsFinal() {
			return fmt.Errorf("%s is a final version. Automatic pre-release publication requires a release candidate", version)
		}
		return nil
	case len(args) == 2 && args[0] == "tag-name":
		version, err := validateVersion(args[1])
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, version.Tag())
		return err
	case len(args) >= 1 && args[0] == "stable-tags":
		for _, tag := range args[1:] {
			if version, err := releaseversion.ParseTag(tag); err == nil && version.IsFinal() {
				fmt.Fprintln(stdout, tag)
			}
		}
		return nil
	case len(args) == 3 && args[0] == "bundle-name":
		version, err := releaseversion.Parse(args[1])
		if err != nil {
			return err
		}
		if !fullSHA.MatchString(args[2]) {
			return errors.New("COMMIT must be a full commit SHA")
		}
		_, err = fmt.Fprintln(stdout, releasestate.BundleName(version, args[2]))
		return err
	}
	return errors.New("usage: scripts/katl-release version VERSION\n       scripts/katl-release tag-name VERSION\n       scripts/katl-release stable-tags [TAG...]\n       scripts/katl-release bundle-name VERSION COMMIT")
}

// upgradeBaselineFile pins the previous final release. journeys reads it at
// the release branch head, and scripts/katl-release-artifacts through
// baseline-tag.
const upgradeBaselineFile = "scripts/production-upgrade-baseline.txt"

// releaseVersionFile names the final release that a release branch builds, as
// one line without the v prefix. The cut writes it and main never has it.
// flake.nix stamps it, and scripts/katl-release-artifacts checks it through
// release-version.
const releaseVersionFile = "scripts/release-version.txt"

func releaseVersionContent(version releaseversion.Version) []byte {
	return []byte(version.String() + "\n")
}

// releaseVersion prints the release that releaseVersionFile's content on stdin
// names. Given the version of a build, it also refuses a final or candidate
// version of any other release. Development builds name their own version.
func releaseVersion(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) > 1 {
		return errors.New("usage: scripts/katl-release release-version [VERSION] < " + releaseVersionFile)
	}
	content, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	line := strings.TrimSuffix(string(content), "\n")
	recorded, err := releaseversion.Parse(line)
	if err != nil || !recorded.IsFinal() {
		return fmt.Errorf("%s must contain one line with a final KatlOS version such as 2026.11.7, got %q", releaseVersionFile, line)
	}
	if len(args) == 1 {
		built, err := releaseversion.Parse(args[0])
		if err != nil {
			return err
		}
		if built.IsPublished() && built.Base() != recorded {
			return fmt.Errorf("cannot build %s: %s records %s", built, releaseVersionFile, recorded)
		}
	}
	_, err = fmt.Fprintln(stdout, recorded)
	return err
}

// parseReleasePin turns the content of a release pin file into the final
// release it names. The content is exactly one line holding a final release
// tag, with an optional trailing newline; surrounding whitespace, CRLF and
// further lines, blank or not, are refused, not trimmed. Errors name file.
func parseReleasePin(file string, content []byte) (releaseversion.Version, error) {
	line := strings.TrimSuffix(string(content), "\n")
	pinned, err := releaseversion.ParseTag(line)
	if err != nil || !pinned.IsFinal() {
		return releaseversion.Version{}, fmt.Errorf("%s must contain one line with a final KatlOS release tag such as v2026.11.7, got %q", file, line)
	}
	return pinned, nil
}

// baselineTag prints the tag that a release pin names, so scripts and
// workflows read every pin by the same rule as journeys. With FILE it reads
// that pin; without, it reads upgradeBaselineFile's content from stdin, so a
// script can pass the pin at another revision.
func baselineTag(args []string, stdin io.Reader, stdout io.Writer) error {
	file := upgradeBaselineFile
	var content []byte
	var err error
	switch len(args) {
	case 0:
		content, err = io.ReadAll(stdin)
	case 1:
		file = args[0]
		content, err = os.ReadFile(file)
	default:
		return errors.New("usage: scripts/katl-release baseline-tag [FILE] < " + upgradeBaselineFile)
	}
	if err != nil {
		return err
	}
	pinned, err := parseReleasePin(file, content)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, pinned.Tag())
	return err
}

// compareFinal orders final versions by their release number.
func compareFinal(a, b releaseversion.Version) int {
	return cmp.Or(cmp.Compare(a.Year, b.Year), cmp.Compare(a.Month, b.Month), cmp.Compare(a.Patch, b.Patch))
}
