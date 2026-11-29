package extensionsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	"github.com/katl-dev/katl/internal/targetfacts"
)

// layoutRepository is the repository name a built layout is resolved under.
// systemextensionbundle.Resolve needs a canonical reference even for a local
// layout. This one names no registry: only the digest selects content.
const layoutRepository = "localhost/extension"

// errStaticTier marks an extension that was checked and refused, as opposed to
// a check that could not run.
var errStaticTier = errors.New("failed the static tier")

type checkReport struct {
	Name   string      `json:"name"`
	Tag    string      `json:"tag"`
	Target checkTarget `json:"target"`
	Tiers  []checkTier `json:"tiers"`
}

type checkTarget struct {
	Version      string `json:"version"`
	Flavour      string `json:"flavour"`
	Architecture string `json:"architecture"`
}

type checkTier struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	// Errors is empty for a tier that ran and absent for one that did not.
	Errors []string `json:"errors,omitzero"`
}

// check tests the built layout of one recipe entry against the KatlOS image at
// image. It reports on a checked extension, and returns errStaticTier when that
// extension is refused. A check that cannot run reports nothing.
func check(ctx context.Context, directory, buildDirectory, image string, c Command, stdout io.Writer) error {
	recipe, entry, err := extensionbuild.ReadEntry(directory, c.Version)
	if err != nil {
		return err
	}
	name, tag := recipe.Name, entry.Tag()
	layout := extensionbuild.LayoutDirectory(buildDirectory, name, entry)
	built, err := extensionbuild.ReadLayout(ctx, layout)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no built layout for %s %s; run %s first", name, tag, authorCommand("build", c))
	}
	if err != nil {
		return fmt.Errorf("read the built layout for %s %s: %w; run %s again", name, tag, err, authorCommand("build", c))
	}

	index, facts, err := katlosimage.ReadImageTargetFacts(image)
	var newer *targetfacts.NewerSchemaError
	if errors.As(err, &newer) {
		return fmt.Errorf("read the KatlOS image at --target: %w. Use the katlctl and extension SDK of that image's KatlOS release", err)
	}
	if err != nil {
		return fmt.Errorf("read the KatlOS image at --target: %w", err)
	}
	if facts == nil {
		return errors.New("the KatlOS image at --target carries no target facts. Use a KatlOS image from a newer release")
	}

	// A bundle that is invalid for this target fails the tier. Any other
	// resolve error means the layout could not be read.
	resolved, refusal := systemextensionbundle.Resolve(ctx, systemextensionbundle.ResolveRequest{
		LayoutDir:    layout,
		Reference:    layoutRepository + ":" + tag + "@" + built.ManifestDigest,
		Architecture: index.Architecture,
	})
	switch {
	case refusal == nil:
		refusal = inspectBundle(resolved, facts.Facts)
	case !errors.Is(refusal, systemextensionbundle.ErrInvalidBundle):
		return fmt.Errorf("read the built layout for %s %s: %w; run %s again", name, tag, refusal, authorCommand("build", c))
	}

	static := checkTier{Name: "static", Result: "passed", Errors: []string{}}
	if refusal != nil {
		static.Result = "failed"
		static.Errors = strings.Split(refusal.Error(), "\n")
	}
	report := checkReport{
		Name:   name,
		Tag:    tag,
		Target: checkTarget{Version: index.Version, Flavour: facts.Facts.Kernel.Flavour, Architecture: index.Architecture},
		Tiers:  []checkTier{static, {Name: "guest", Result: "not run"}},
	}
	if err := report.write(stdout, c.Output); err != nil {
		return err
	}
	if refusal != nil {
		return fmt.Errorf("%s %s %w on KatlOS %s %s", name, tag, errStaticTier, report.Target.Version, report.Target.Flavour)
	}
	return nil
}

// inspectBundle returns every reason the target refuses the bundle's contents.
func inspectBundle(resolved systemextensionbundle.Resolved, target targetfacts.Facts) error {
	payloads := make(map[string]io.ReaderAt, len(resolved.Payloads))
	for _, payload := range resolved.Payloads {
		payloads[payload.Descriptor.FileName] = bytes.NewReader(payload.Data)
	}
	record, err := systemextensionbundle.Inspect(resolved.Bundle, payloads, target, nil)
	return errors.Join(err, systemextensionbundle.Evaluate(record.Requires, systemextensionbundle.RequirementFacts(target)))
}

func (r checkReport) write(w io.Writer, output string) error {
	if output == "json" {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(r)
	}
	static, guest := r.Tiers[0], r.Tiers[1]
	var text strings.Builder
	fmt.Fprintf(&text, "tested %s %s\n", r.Name, r.Tag)
	fmt.Fprintf(&text, "  target        KatlOS %s %s %s\n", r.Target.Version, r.Target.Flavour, r.Target.Architecture)
	fmt.Fprintf(&text, "  static        %s\n", static.Result)
	for _, line := range static.Errors {
		fmt.Fprintf(&text, "    %s\n", line)
	}
	fmt.Fprintf(&text, "  guest         %s; no guest runner\n", guest.Result)
	_, err := io.WriteString(w, text.String())
	return err
}
