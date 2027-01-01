package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/installer/systemextensionbundle"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/spf13/cobra"
)

// publish takes the layout that build wrote for a recipe version, or without a
// name the images that were built elsewhere.
func newPublishCommand(ctx context.Context, stdout io.Writer) *cobra.Command {
	var ref, name, artifactVersion, payloadVersion, architecture, createdAt string
	var runtimeInterfaces, sysextPaths, confextPaths []string
	var packOnly bool
	legacyFlags := []string{"name", "artifact-version", "payload-version", "architecture", "runtime-interface", "sysext", "created-at"}
	cmd := &cobra.Command{
		Use:   "publish [NAME [VERSION]]",
		Short: "Immutably publish a system extension OCI bundle",
		Long: "With NAME, publish the layout that build wrote for one recipe version of extensions/NAME in the current\n" +
			"directory to the repository that --ref names, under the tag VERSION-katl.REVISION, and print the reference with\n" +
			"its digest for systemExtensions[].bundle. Nothing is built. A tag of the same inputs is left alone, and a tag of\n" +
			"other inputs is refused.\n" +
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
				if published.PublishedSDK != "" {
					fmt.Fprintf(stdout, "published with SDK %s; raise the revision to rebuild with %s\n", published.PublishedSDK, published.BuiltSDK)
				}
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
