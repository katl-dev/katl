package main

import (
	"context"
	"io"
	"os"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/katl-dev/katl/internal/extensionsdk/launcher"
	"github.com/spf13/cobra"
)

// The author commands start the extension SDK image in the workspace, which
// is the current directory, and contain no build logic of their own.
func newAuthorCommands(ctx context.Context, stdout, stderr io.Writer) []*cobra.Command {
	author := func(verb string, command *cobra.Command) *cobra.Command {
		command.RunE = func(cmd *cobra.Command, args []string) error {
			sdk := extensionsdk.Command{Verb: verb, Name: args[0]}
			if verb == "pin" || len(args) == 2 {
				sdk.Version = args[1]
			}
			sdk.ResetRevision, _ = cmd.Flags().GetBool("reset-revision")
			if verb == "test" {
				sdk.Output, _ = cmd.Flags().GetString("output")
			}
			if _, err := extensionsdk.Parse(sdk.Args()); err != nil {
				return err
			}
			workspace, err := os.Getwd()
			if err != nil {
				return err
			}
			image, _ := cmd.Flags().GetString("sdk")
			runner := launcher.New(version, workspace, image)
			if verb == "test" {
				// --target names a host file, so it is consumed here like --sdk.
				target, _ := cmd.Flags().GetString("target")
				if err := runner.MountTarget(target); err != nil {
					return err
				}
			}
			return runner.Start(ctx, sdk, stdout, stderr)
		}
		// --sdk selects the image and is consumed here: it never reaches the SDK's argv.
		command.Flags().String("sdk", "", "run this extension SDK image, "+extensionsdk.Repository+"@sha256:DIGEST, for this command only")
		command.Example = "katl-extension " + command.Use + " --sdk " + extensionsdk.Repository + "@sha256:DIGEST"
		return command
	}

	pin := author("pin", &cobra.Command{
		Use:   "pin NAME VERSION",
		Short: "Write the SHA-256 of each source of a recipe version into the recipe",
		Long: "Download each source of the recipe entry for VERSION of extensions/NAME and write its SHA-256 into recipe.yaml in place.\n" +
			"Only those digests change, and the entry's revision when --reset-revision is set; comments, annotations\n" +
			"and every other entry stay as written. The command never prompts.\n\n" + sdkNote,
		Args: cobra.ExactArgs(2),
	})
	pin.Flags().Bool("reset-revision", false, "set the entry's revision to 1, for a new upstream version")

	test := author("test", &cobra.Command{
		Use:   "test NAME [VERSION]",
		Short: "Check a built extension against a KatlOS image",
		Long: "Check the layout that build wrote for one recipe version of extensions/NAME against the KatlOS install or upgrade\n" +
			"image that --target names. The static tier resolves the layout, inspects its content against the facts the image\n" +
			"carries and evaluates the extension's requirements. The guest tier is reported as not run: there is no guest\n" +
			"runner. The command exits non-zero when the static tier fails. VERSION may be omitted when the recipe lists one\n" +
			"version.\n\n" + sdkNote,
		Args: cobra.RangeArgs(1, 2),
	})
	test.Flags().String("target", "", "check against this KatlOS install or upgrade image file (required)")
	test.Flags().StringP("output", "o", "text", "output format: text, json")
	_ = test.RegisterFlagCompletionFunc("output", cobra.FixedCompletions([]string{"text", "json"}, cobra.ShellCompDirectiveNoFileComp))
	test.Example = "katl-extension test NAME [VERSION] --target katlos-install-2026.11.9-x86_64.squashfs"

	fetch := &cobra.Command{
		Use:   "fetch [NAME]",
		Short: "Download everything that build and test need",
		Long: "Fill the cache for the extension SDK, the targets that " + extensionsdk.WorkspaceFile + " names and the sources of every\n" +
			"version of extensions/NAME, or of every extension without NAME. A digest is written into\n" +
			extensionsdk.WorkspaceFile + " only where one is missing. Each target's facts are checked against the release's image\n" +
			"metadata; no image is downloaded. Afterwards build and test run with networking denied.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
				if _, err := extensionsdk.Parse([]string{"fetch", name}); err != nil {
					return err
				}
			}
			workspace, err := os.Getwd()
			if err != nil {
				return err
			}
			image, _ := cmd.Flags().GetString("sdk")
			return launcher.New(version, workspace, image).Fetch(ctx, name, stdout, stderr)
		},
	}
	fetch.Flags().String("sdk", "", "fetch with this extension SDK image, "+extensionsdk.Repository+"@sha256:DIGEST, and write nothing into "+extensionsdk.WorkspaceFile)
	fetch.Example = "katl-extension fetch [NAME]"

	return []*cobra.Command{
		fetch,
		author("new", &cobra.Command{
			Use:   "new NAME",
			Short: "Create a recipe and unit skeleton for a new system extension in extensions/NAME",
			Long: "Create extensions/NAME with a recipe and a unit skeleton. In a workspace without " + extensionsdk.WorkspaceFile + ", also write\n" +
				"it with the version and digest of the SDK that ran, unless --sdk selected it.\n\n" + sdkNote,
			Args: cobra.ExactArgs(1),
		}),
		pin,
		author("build", &cobra.Command{
			Use:   "build NAME [VERSION]",
			Short: "Build a recipe version into a local OCI layout without running any of its content",
			Long: "Assemble the sysext of one recipe version of extensions/NAME from the sources that pin or fetch cached, the\n" +
				"recipe's install entries and rootfs usr and opt, assemble a confext from rootfs/etc when it has files, and write\n" +
				"the bundle as an OCI layout under _build. The build is unprivileged, has no network and runs no extension code\n" +
				"unless the recipe has a build script. VERSION may be omitted when the recipe lists one version. The build inspects\n" +
				"the content against the facts of the newest target in " + extensionsdk.WorkspaceFile + ", which fetch downloads. Without a\n" +
				"target it refuses content that only a target's facts can judge.\n\n" + sdkNote,
			Args: cobra.RangeArgs(1, 2),
		}),
		test,
	}
}

var sdkNote = "The command runs in the extension SDK image of the release that " + extensionsdk.WorkspaceFile + " names, or for new\n" +
	"and pin without one of this katl-extension's release, with podman or docker. build and test use only the recorded\n" +
	"digest and what is already present. The container sees the current directory, which is the\n" +
	"workspace, and for test the --target image, read-only. A katl-extension that is not a release, such as a development\n" +
	"build, needs " + extensionsdk.WorkspaceFile + " or --sdk to name the SDK."
