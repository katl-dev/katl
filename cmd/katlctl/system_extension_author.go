package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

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
			launcher := newExtensionSDK(workspace, image)
			if verb == "test" {
				// --target names a host file, so it is consumed here like --sdk.
				target, _ := cmd.Flags().GetString("target")
				if launcher.target, err = targetImage(target); err != nil {
					return err
				}
			}
			return launcher.Start(ctx, sdk, stdout, stderr)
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
	addOutputFlag(test, new(string), "text", "text", "json")
	test.Example = "katlctl system-extension test NAME [VERSION] --target katlos-install-2026.11.9-x86_64.squashfs"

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
		test,
	}
}

// targetImage returns the absolute path of the file --target names, which the
// launcher mounts for the SDK to read. The SDK decides whether it is a KatlOS
// image.
func targetImage(path string) (string, error) {
	refuse := func(cause error) (string, error) {
		return "", fmt.Errorf("--target must name a readable KatlOS install or upgrade image file, for example --target katlos-install-2026.11.9-x86_64.squashfs: %w", cause)
	}
	if path == "" {
		return refuse(errors.New("--target is not set"))
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return refuse(err)
	}
	// Stat comes first: opening a named pipe would block.
	info, err := os.Stat(absolute)
	if err != nil {
		return refuse(err)
	}
	if !info.Mode().IsRegular() {
		return refuse(fmt.Errorf("%s is not a regular file", absolute))
	}
	file, err := os.Open(absolute)
	if err != nil {
		return refuse(err)
	}
	file.Close()
	return absolute, nil
}

var sdkNote = "The command runs in the extension SDK image of this katlctl's release, with podman or docker. The container sees\n" +
	"the current directory, which is the workspace, and for test the --target image, read-only. A katlctl that is not a\n" +
	"release, such as a development build, needs --sdk to name an image by digest."
