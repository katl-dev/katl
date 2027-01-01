package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/extensionbuild"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	digest "github.com/opencontainers/go-digest"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	agentapi "github.com/katl-dev/katl/internal/katlc/agentapi"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
)

type systemExtensionStatusOptions struct {
	verbose bool
	target  managementTargetOptions
	timeout time.Duration
	output  string
	// failOnReverification makes a failed or impossible re-verification fail
	// the command.
	failOnReverification bool
}

type systemExtensionStatusReport struct {
	Node                 string                            `json:"node"`
	Extensions           []*agentapi.SystemExtensionStatus `json:"extensions"`
	LegacyAcceptanceRule string                            `json:"legacyAcceptanceRule,omitempty"`
	// Admissions is keyed by extension name.
	Admissions    map[string]*extensionAdmissionReport `json:"admissions,omitempty"`
	AdmissionNote string                               `json:"admissionNote,omitempty"`
	// DefaultPolicyAssumed is set when an admission was checked under the
	// default policy because no --config supplied one.
	DefaultPolicyAssumed bool `json:"defaultPolicyAssumed,omitempty"`
}

const legacyExtensionRuleLabel = "Legacy extension acceptance rule"

func newSystemExtensionCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	cmd := &cobra.Command{Use: "system-extension", Short: "Build, inspect and publish system extensions"}
	cmd.AddCommand(newSystemExtensionStatusCommand(ctx, stdout, stderr))
	cmd.AddCommand(newSystemExtensionInspectCommand(ctx, stdout, false))
	cmd.AddCommand(newSystemExtensionInspectCommand(ctx, stdout, true))
	cmd.AddCommand(newSystemExtensionPublishCommand(ctx, stdout))
	cmd.AddCommand(newSystemExtensionAuthorCommands(ctx, stdout, stderr)...)
	return cmd
}

type systemExtensionInspectReport struct {
	Reference            string                             `json:"reference"`
	OCIManifestDigest    string                             `json:"ociManifestDigest"`
	BundleManifestDigest string                             `json:"bundleManifestDigest"`
	Bundle               systemextensionbundle.Bundle       `json:"bundle"`
	Payloads             []systemextensionbundle.Descriptor `json:"payloads"`
	// SBOMs are the SBOM manifests that the registry lists with a v3 bundle.
	SBOMs []string `json:"sboms,omitempty"`
}

// bundleSBOMs lists the SBOM referrers of a bundle, each by manifest digest.
func bundleSBOMs(ctx context.Context, reference, manifestDigest string) ([]string, error) {
	named, err := payloadbundle.ParseReference(reference)
	if err != nil {
		return nil, err
	}
	repository, err := payloadbundle.NewRepository(named.Name(), nil, true)
	if err != nil {
		return nil, err
	}
	referrers, err := payloadbundle.ListReferrers(ctx, repository, digest.Digest(manifestDigest), extensionbuild.SBOMMediaType, 16)
	if err != nil && !errors.Is(err, payloadbundle.ErrReferrerLimit) {
		return nil, fmt.Errorf("list the SBOMs of %s: %w", reference, err)
	}
	var sboms []string
	for _, referrer := range referrers {
		// A registry without the referrers API does not filter by type.
		if referrer.ArtifactType == extensionbuild.SBOMMediaType {
			sboms = append(sboms, referrer.Digest.String())
		}
	}
	return sboms, nil
}

func newSystemExtensionInspectCommand(ctx context.Context, stdout io.Writer, validate bool) *cobra.Command {
	use := "inspect OCI_REFERENCE"
	short := "Inspect a system extension bundle from an OCI registry"
	if validate {
		use = "validate OCI_REFERENCE"
		short = "Mechanically validate a system extension bundle"
	}
	var architecture, runtimeInterface, output string
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			resolved, err := systemextensionbundle.Resolve(ctx, systemextensionbundle.ResolveRequest{
				Reference:        args[0],
				Architecture:     architecture,
				RuntimeInterface: runtimeInterface,
			})
			if err != nil {
				return err
			}
			report := systemExtensionInspectReport{
				Reference:            resolved.Reference,
				OCIManifestDigest:    resolved.OCIManifestDigest,
				BundleManifestDigest: resolved.BundleManifestDigest,
				Bundle:               resolved.Bundle,
			}
			for _, payload := range resolved.Payloads {
				report.Payloads = append(report.Payloads, payload.Descriptor)
			}
			if resolved.Bundle.ArtifactKind == systemextensionbundle.ABIArtifactKind {
				if report.SBOMs, err = bundleSBOMs(ctx, args[0], resolved.OCIManifestDigest); err != nil {
					return err
				}
			}
			if output == "json" {
				return json.NewEncoder(stdout).Encode(report)
			}
			if output != "text" {
				return fmt.Errorf("--output must be text or json")
			}
			if validate {
				fmt.Fprintf(stdout, "valid system extension bundle %s\n", report.Reference)
			}
			fmt.Fprintf(stdout, "name: %s\nartifact-version: %s\npayload-version: %s\narchitecture: %s\noci-manifest-digest: %s\nbundle-manifest-digest: %s\n",
				report.Bundle.Name, report.Bundle.ArtifactVersion, report.Bundle.PayloadVersion, report.Bundle.Architecture,
				report.OCIManifestDigest, report.BundleManifestDigest)
			if report.Bundle.ArtifactKind == systemextensionbundle.ABIArtifactKind {
				fmt.Fprintf(stdout, "artifact-kind: %s\n", report.Bundle.ArtifactKind)
				for _, requirement := range report.Bundle.Requires {
					entry, err := json.Marshal(requirement)
					if err != nil {
						return err
					}
					fmt.Fprintf(stdout, "requires: %s\n", entry)
				}
				for _, claim := range report.Bundle.Claims {
					fmt.Fprintf(stdout, "claims: %s %s\n", claim.Kind, claim.Name)
				}
				fmt.Fprintln(stdout, "compatibility: not evaluated; requirements are decided against a target")
				for _, sbom := range report.SBOMs {
					fmt.Fprintf(stdout, "sbom: %s\n", sbom)
				}
			}
			for _, payload := range report.Payloads {
				fmt.Fprintf(stdout, "payload: %s %s %s %d\n", payload.Role, payload.FileName, payload.Digest, payload.SizeBytes)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&architecture, "architecture", "", "optional target architecture compatibility check")
	cmd.Flags().StringVar(&runtimeInterface, "runtime-interface", "", "optional target KatlOS runtime interface compatibility check")
	addOutputFlag(cmd, &output, "text", "text", "json")
	return cmd
}

func newSystemExtensionPublishCommand(ctx context.Context, stdout io.Writer) *cobra.Command {
	var ref, name, artifactVersion, payloadVersion, architecture, createdAt string
	var runtimeInterfaces, sysextPaths, confextPaths []string
	var packOnly bool
	legacyFlags := []string{"name", "artifact-version", "payload-version", "architecture", "runtime-interface", "sysext", "created-at"}
	cmd := &cobra.Command{
		Use:   "publish [NAME [VERSION]]",
		Short: "Immutably publish a system extension OCI bundle",
		Long: "With NAME, publish the layout that build wrote for one recipe version of extensions/NAME in the current\n" +
			"directory to the repository that --ref names, under the tag VERSION-katl.REVISION, and print the reference with\n" +
			"its digest for systemExtensions[].bundle. Nothing is built, and a tag that names another digest is refused.\n" +
			"Registry credentials come from the Docker configuration. VERSION may be omitted when the recipe lists one\n" +
			"version.\n\n" +
			"Without NAME, build and publish a legacy bundle from raw --sysext and --confext images to the tagged --ref.",
		Args: cobra.MaximumNArgs(2),
		// The legacy form's flags are required only without NAME. Cobra checks
		// required flags after PreRunE.
		PreRunE: func(cmd *cobra.Command, args []string) error {
			for _, flagName := range legacyFlags {
				if len(args) == 0 {
					if err := cmd.MarkFlagRequired(flagName); err != nil {
						return err
					}
				} else if cmd.Flags().Changed(flagName) {
					return fmt.Errorf("--%s builds a legacy bundle and cannot be used with NAME", flagName)
				}
			}
			if len(args) > 0 && packOnly {
				return fmt.Errorf("--pack-only builds a legacy bundle and cannot be used with NAME")
			}
			return nil
		},
		RunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				if ref == "" {
					return fmt.Errorf("--ref is required: name the repository, REGISTRY/REPOSITORY/NAME")
				}
				entryVersion := ""
				if len(args) == 2 {
					entryVersion = args[1]
				}
				published, err := extensionsdk.Publish(ctx, extensionsdk.PublishRequest{Name: args[0], Version: entryVersion, Repository: ref})
				if err != nil {
					return err
				}
				action := "published"
				if published.Existing {
					action = "already-published"
				}
				fmt.Fprintf(stdout, "%s: %s@%s\n", action, published.Reference, published.ManifestDigest)
				return nil
			}
			created, err := time.Parse(time.RFC3339, createdAt)
			if err != nil || created.Format(time.RFC3339) != createdAt {
				return fmt.Errorf("--created-at must be canonical RFC3339")
			}
			inputs := make([]systemextensionbundle.Input, 0, len(sysextPaths)+len(confextPaths))
			for _, inputPath := range sysextPaths {
				inputs = append(inputs, systemextensionbundle.Input{
					Path: inputPath, Role: systemextensionbundle.SysextRole,
					FileName: filepath.Base(inputPath),
				})
			}
			for _, inputPath := range confextPaths {
				inputs = append(inputs, systemextensionbundle.Input{
					Path: inputPath, Role: systemextensionbundle.ConfextRole,
					FileName: filepath.Base(inputPath),
				})
			}
			build := systemextensionbundle.BuildRequest{
				Name: name, ArtifactVersion: artifactVersion, PayloadVersion: payloadVersion,
				Architecture: architecture, SupportedRuntimeInterfaces: runtimeInterfaces,
				CreatedAt: created, Payloads: inputs,
			}
			annotations := map[string]string{
				ocispec.AnnotationTitle:       "KatlOS " + name + " system extension",
				ocispec.AnnotationDescription: "System extension bundle produced with Katl's shared payload-bundle publisher",
			}
			if packOnly {
				packed, built, err := systemextensionbundle.Pack(ctx, build, annotations)
				if err != nil {
					return err
				}
				fmt.Fprintf(stdout, "packed: %s\nbundle-manifest-digest: %s\n", packed.ManifestDigest, built.ManifestHash)
				return nil
			}
			if strings.TrimSpace(ref) == "" {
				return fmt.Errorf("--ref is required unless --pack-only is used")
			}
			published, built, err := systemextensionbundle.Publish(ctx, systemextensionbundle.PublishRequest{
				Reference: ref, Build: build, Annotations: annotations,
			})
			if err != nil {
				return err
			}
			action := "published"
			if published.Existing {
				action = "already-published"
			}
			fmt.Fprintf(stdout, "%s: %s@%s\nbundle-manifest-digest: %s\n",
				action, ref, published.ManifestDigest, built.ManifestHash)
			return nil
		},
	}
	cmd.Flags().StringVar(&ref, "ref", "", "OCI destination: REGISTRY/REPOSITORY with NAME, REGISTRY/REPOSITORY:TAG without")
	cmd.Flags().StringVar(&name, "name", "", "extension bundle name")
	cmd.Flags().StringVar(&artifactVersion, "artifact-version", "", "immutable producer artifact version")
	cmd.Flags().StringVar(&payloadVersion, "payload-version", "", "application payload version")
	cmd.Flags().StringVar(&architecture, "architecture", "", "systemd extension architecture")
	cmd.Flags().StringSliceVar(&runtimeInterfaces, "runtime-interface", nil, "compatible KatlOS runtime interface (repeatable)")
	cmd.Flags().StringSliceVar(&sysextPaths, "sysext", nil, "sysext raw image path (repeatable)")
	cmd.Flags().StringSliceVar(&confextPaths, "confext", nil, "confext raw image path (repeatable)")
	cmd.Flags().StringVar(&createdAt, "created-at", "", "reproducible creation timestamp in RFC3339")
	cmd.Flags().BoolVar(&packOnly, "pack-only", false, "pack and validate the OCI envelope without contacting a registry")
	return cmd
}

func newSystemExtensionStatusCommand(ctx context.Context, stdout, stderr io.Writer) *cobra.Command {
	_ = stderr
	opts := systemExtensionStatusOptions{timeout: defaultManagementTimeout, output: "text"}
	cmd := &cobra.Command{
		Use:   "status [NAME]",
		Short: "Show extension state and failures; use --verbose for details",
		Long: "Show extension state and failures; use --verbose for details.\n\n" +
			"NAME is a name from the NAME column, such as registry.example/extensions/chrony, " +
			"or its last segment, such as chrony, when no other extension on the node ends in it.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = strings.TrimSpace(args[0])
			}
			return runSystemExtensionStatus(ctx, opts, name, stdout)
		},
	}
	addManagementTargetFlags(cmd, &opts.target)
	cmd.Flags().BoolVar(&opts.verbose, "verbose", false, "include artifact digests, files, payloads, and healthy units")
	cmd.Flags().BoolVar(&opts.failOnReverification, "fail-on-reverification-failure", false, "after the report, exit non-zero if an extension admission does not re-verify or the node's records cannot be re-verified")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "management request timeout")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "json")
	return cmd
}

func runSystemExtensionStatus(ctx context.Context, opts systemExtensionStatusOptions, selectedName string, stdout io.Writer) error {
	if err := validateHostOutput(opts.output); err != nil {
		return err
	}
	session, err := openManagementSession(ctx, opts.target, opts.timeout)
	if err != nil {
		return err
	}
	defer session.close()
	node := hostTargetName(session.target)
	status, err := session.client.GetNodeStatus(session.ctx, &agentapi.GetNodeStatusRequest{})
	if err != nil {
		return fmt.Errorf("read status from %s: %w", node, err)
	}
	extensions := status.GetSystemExtensions()
	if selectedName != "" {
		selected, err := selectSystemExtension(extensions, node, selectedName)
		if err != nil {
			return err
		}
		extensions = []*agentapi.SystemExtensionStatus{selected}
	}
	admissions, err := readExtensionAdmissions(ctx, session, opts.target.clusterConfigPath, extensions, status.GetCurrentGenerationId())
	if err != nil {
		return err
	}
	report := systemExtensionStatusReport{
		Node: node, Extensions: extensions, LegacyAcceptanceRule: status.GetLegacyExtensionAcceptanceRule(),
	}
	report.Admissions, report.AdmissionNote, report.DefaultPolicyAssumed = admissions.Reports, admissions.Note, admissions.DefaultPolicyAssumed
	if opts.output == "json" {
		err = json.NewEncoder(stdout).Encode(report)
	} else {
		err = writeSystemExtensionStatus(stdout, report, opts.verbose)
	}
	if err != nil || !opts.failOnReverification {
		return err
	}
	return admissions.reverificationError(node)
}

// selectSystemExtension returns the extension that selected names: by its full
// name, or else by the last segment of exactly one name.
func selectSystemExtension(extensions []*agentapi.SystemExtensionStatus, node, selected string) (*agentapi.SystemExtensionStatus, error) {
	var names, matched []string
	var match *agentapi.SystemExtensionStatus
	for _, extension := range extensions {
		name := extension.GetName()
		if name == selected {
			return extension, nil
		}
		names = append(names, name)
		if path.Base(name) == selected {
			match, matched = extension, append(matched, name)
		}
	}
	switch {
	case len(matched) == 1:
		return match, nil
	case len(matched) > 1:
		return nil, fmt.Errorf("node %s has more than one system extension named %q; give one of these full names: %s", node, selected, strings.Join(matched, ", "))
	case len(names) == 0:
		return nil, fmt.Errorf("node %s has no desired or observed system extensions", node)
	}
	return nil, fmt.Errorf("node %s has no desired or observed system extension named %q; it has: %s", node, selected, strings.Join(names, ", "))
}

func writeSystemExtensionStatus(stdout io.Writer, report systemExtensionStatusReport, verbose bool) error {
	w := newTable(stdout)
	if report.LegacyAcceptanceRule != "" {
		w.row(legacyExtensionRuleLabel + ": " + report.LegacyAcceptanceRule)
		w.row()
	}
	if report.AdmissionNote != "" {
		w.row("Extension admissions: " + report.AdmissionNote)
		w.row()
	}
	if report.DefaultPolicyAssumed {
		w.row("Extension policy: " + defaultPolicyAssumption)
		w.row()
	}
	w.row("NAME", "DESIRED", "STAGED", "ACTIVE", "COMPATIBILITY", "ADMISSION", "GENERATION", "REBOOT")
	for _, extension := range report.Extensions {
		generationID := extension.GetObservedGenerationId()
		if extension.GetRebootRequired() {
			generationID = extension.GetObservedGenerationId() + " -> " + extension.GetDesiredGenerationId()
		}
		admission := report.Admissions[extension.GetName()]
		w.row(extension.GetName(), extension.GetDesiredState(), extension.GetStagingState(), extension.GetActivationState(), extension.GetCompatibility(), admissionVerdict(admission), generationID, yesNo(extension.GetRebootRequired()))
		switch {
		case admission != nil:
			w.row("", "admission", admission.describe())
		case report.AdmissionNote == "":
			w.row("", "admission", describeMissingAdmission(extension))
		}
		if verbose && extension.GetSubmittedReference() != "" {
			w.row("", "bundle", extension.GetSubmittedReference())
			w.row("", "digests", fmt.Sprintf("oci=%s bundle=%s", extension.GetOciManifestDigest(), extension.GetBundleManifestDigest()))
		}
		for _, payload := range extension.GetPayloads() {
			if payload.GetMountPath() != "" {
				w.row("", "mount", payload.GetMountPath())
			}
			if verbose {
				w.row("", "payload", fmt.Sprintf("%s %s selected=%s active=%s digest=%s", payload.GetRole(), payload.GetName(), yesNo(payload.GetSelected()), yesNo(payload.GetActive()), payload.GetDigest()))
			}
		}
		for _, file := range extension.GetFiles() {
			if verbose {
				w.row("", "file", fmt.Sprintf("%s mode=%#o sha256=%s", file.GetPath(), file.GetMode(), file.GetSha256()))
			}
		}
		for _, unit := range extension.GetUnits() {
			failed := unit.GetFailureDiagnostic() != "" || unit.GetActiveState() == "failed" ||
				unit.GetLoadState() == "error" || unit.GetLoadState() == "not-found" ||
				(unit.GetResult() != "" && unit.GetResult() != "success")
			if !verbose && !failed {
				continue
			}
			w.row("", "unit", fmt.Sprintf("%s enabled=%s boot-health=%s %s/%s result=%s", unit.GetName(), yesNo(unit.GetEnable()), yesNo(unit.GetRequiredForBootHealth()), unit.GetActiveState(), unit.GetSubState(), unit.GetResult()))
			if unit.GetFailureDiagnostic() != "" {
				w.row("", "", strings.ReplaceAll(unit.GetFailureDiagnostic(), "\n", "\n\t\t"))
			}
		}
	}
	return w.flush()
}
