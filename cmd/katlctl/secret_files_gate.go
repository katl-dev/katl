package main

import (
	"bytes"
	"errors"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/katl-dev/katl/internal/installer/configbundle"
)

// errSecretFilesUnsupported is the one refusal for secret file sets until
// provisioning exists (#1534, #1550). Removing this file and the hook in
// preRun lifts it.
var errSecretFilesUnsupported = errors.New("secret files are not supported by this katlctl yet (#1534)")

// submitsConfig lists the commands that send the configuration, or a rendering
// of it, to a node. TestConfigCommandsAreClassified fails for any command with
// a --config flag that is neither here nor in its list of commands that do not
// submit, so a new command cannot skip the gate unnoticed.
var submitsConfig = map[string]bool{
	"katlctl cluster apply":       true,
	"katlctl cluster bootstrap":   true,
	"katlctl config render-node":  true,
	"katlctl install apply":       true,
	"katlctl node apply":          true,
	"katlctl node apply validate": true,
	"katlctl node join":           true,
	"katlctl node upgrade":        true,
}

func preRun(command *cobra.Command, args []string) error {
	if err := validateCommandFlags(command, args); err != nil {
		return err
	}
	return refuseSecretFiles(command)
}

// refuseSecretFiles runs before the command contacts any node. A config that
// cannot be read is left to the command, which reports it.
func refuseSecretFiles(command *cobra.Command) error {
	if !submitsConfig[command.CommandPath()] {
		return nil
	}
	flag := command.Flags().Lookup("config")
	if flag == nil || strings.TrimSpace(flag.Value.String()) == "" {
		return nil
	}
	data, err := os.ReadFile(strings.TrimSpace(flag.Value.String()))
	if err != nil {
		return nil
	}
	declares := false
	if source, err := configbundle.DecodeSource(bytes.NewReader(data)); err == nil {
		declares = source.DeclaresSecretFiles()
	} else if bundle, err := configbundle.ReadBundle(bytes.NewReader(data), ""); err == nil {
		declares = bundle.SecretFiles
	}
	if declares {
		return errSecretFilesUnsupported
	}
	return nil
}
