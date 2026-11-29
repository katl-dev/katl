package main

import (
	"context"
	"io"
	"os"

	"github.com/katl-dev/katl/internal/extensionsdk"
	"github.com/spf13/cobra"
)

// The author commands start the extension SDK image in the workspace, which
// is the current directory, and contain no build logic of their own.
func newSystemExtensionAuthorCommands(ctx context.Context, stdout, stderr io.Writer) []*cobra.Command {
	author := func(verb string, command *cobra.Command) *cobra.Command {
		command.RunE = func(cmd *cobra.Command, args []string) error {
			sdk := extensionsdk.Command{Verb: verb, Name: args[0]}
			if verb == "pin" || len(args) == 2 {
				sdk.Version = args[1]
			}
			sdk.ResetRevision, _ = cmd.Flags().GetBool("reset-revision")
			if _, err := extensionsdk.Parse(sdk.Args()); err != nil {
				return err
			}
			workspace, err := os.Getwd()
			if err != nil {
				return err
			}
			image, _ := cmd.Flags().GetString("sdk")
			return newExtensionSDK(workspace, image).Start(ctx, sdk, stdout, stderr)
		}
		// --sdk selects the image and is consumed here: it never reaches the SDK's argv.
		command.Flags().String("sdk", "", "run this extension SDK image, "+extensionsdk.Repository+"@sha256:DIGEST, instead of the one of this katlctl's release")
		command.Example = "katlctl system-extension " + command.Use + " --sdk " + extensionsdk.Repository + "@sha256:DIGEST"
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

	return []*cobra.Command{
		author("new", &cobra.Command{
			Use:   "new NAME",
			Short: "Create a recipe and unit skeleton for a new system extension in extensions/NAME",
			Long:  "Create extensions/NAME with a recipe and a unit skeleton.\n\n" + sdkNote,
			Args:  cobra.ExactArgs(1),
		}),
		pin,
		author("build", &cobra.Command{
			Use:   "build NAME [VERSION]",
			Short: "Build a recipe version into a local OCI layout without running any of its content",
			Long: "Fetch the pinned sources of one recipe version of extensions/NAME, assemble the sysext from the recipe's install\n" +
				"entries and rootfs usr and opt, assemble a confext from rootfs/etc when it has files, and write the bundle as\n" +
				"an OCI layout under _build. The build is unprivileged and runs no extension code. VERSION may be omitted when\n" +
				"the recipe lists one version. The build does not check the extension against a target.\n\n" + sdkNote,
			Args: cobra.RangeArgs(1, 2),
		}),
	}
}

var sdkNote = "The command runs in the extension SDK image of this katlctl's release, with podman or docker, and reads and\n" +
	"writes only the current directory, which is the workspace. A katlctl that is not a release, such as a development\n" +
	"build, needs --sdk to name an image by digest."
