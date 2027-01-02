package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/katl-dev/katl/internal/installer/configbundle"
	"github.com/katl-dev/katl/internal/installer/payloadbundle"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

type configResolveOptions struct {
	node   string
	output string
}

func newConfigResolveCommand(stdout, stderr io.Writer) *cobra.Command {
	opts := configResolveOptions{output: "yaml"}
	cmd := &cobra.Command{
		Use:   "resolve SOURCE --node NODE",
		Short: "Show the effective configuration for one node",
		Args:  cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			if opts.output != "yaml" && opts.output != "json" {
				return fmt.Errorf("--output = %q, want yaml or json", opts.output)
			}
			resolveTag := func(ctx context.Context, ref string) (string, error) {
				return payloadbundle.ResolveTag(ctx, ref, extensionRegistryClient)
			}
			report, err := inspectNodeConfig(command.Context(), "katlctl config resolve", args[0], opts.node, resolveTag, stderr)
			if err != nil {
				return err
			}
			return writeConfigInspection(stdout, opts.output, report)
		},
	}
	cmd.Flags().StringVar(&opts.node, "node", "", "node name to resolve (required for multi-node configs)")
	addOutputFlag(cmd, &opts.output, opts.output, "yaml", "json")
	return cmd
}

type configDiffOptions struct {
	node   string
	output string
}

func newConfigDiffCommand(stdout, stderr io.Writer) *cobra.Command {
	opts := configDiffOptions{output: "text"}
	cmd := &cobra.Command{
		Use:   "diff BEFORE AFTER --node NODE",
		Short: "Compare effective node configuration",
		Args:  cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			if opts.output != "text" && opts.output != "yaml" && opts.output != "json" {
				return fmt.Errorf("--output = %q, want text, yaml, or json", opts.output)
			}
			before, err := inspectNodeConfig(command.Context(), "katlctl config diff", args[0], opts.node, nil, stderr)
			if err != nil {
				return fmt.Errorf("resolve before config: %w", err)
			}
			after, err := inspectNodeConfig(command.Context(), "katlctl config diff", args[1], opts.node, nil, stderr)
			if err != nil {
				return fmt.Errorf("resolve after config: %w", err)
			}
			report, err := configbundle.DiffNodeResolutions(before, after)
			if err != nil {
				return err
			}
			if opts.output == "text" {
				return writeConfigDiffText(stdout, report)
			}
			return writeConfigInspection(stdout, opts.output, report)
		},
	}
	cmd.Flags().StringVar(&opts.node, "node", "", "node name to compare (required for multi-node configs)")
	addOutputFlag(cmd, &opts.output, opts.output, "text", "yaml", "json")
	return cmd
}

// inspectNodeConfig loads the effective configuration of one node. It acquires
// no extension, so it needs no target KatlOS image; see
// configbundle.InspectSourceNode for what resolveTag adds.
func inspectNodeConfig(ctx context.Context, createdBy, sourcePath, nodeName string, resolveTag func(context.Context, string) (string, error), stderr io.Writer) (configbundle.NodeResolution, error) {
	report, warnings, err := configbundle.InspectSourceNode(configbundle.BuildRequest{
		Context:        ctx,
		SourcePath:     sourcePath,
		KatlctlVersion: version,
		KatlctlCommit:  commit,
		CreatedBy:      createdBy,
	}, nodeName, resolveTag)
	if err != nil {
		return configbundle.NodeResolution{}, err
	}
	if err := writeCompilationWarnings(stderr, warnings); err != nil {
		return configbundle.NodeResolution{}, err
	}
	return report, nil
}

func writeConfigInspection(stdout io.Writer, output string, report any) error {
	switch output {
	case "json":
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal config inspection: %w", err)
		}
		_, err = stdout.Write(append(data, '\n'))
		return err
	case "yaml":
		data, err := yaml.Marshal(report)
		if err != nil {
			return fmt.Errorf("marshal config inspection: %w", err)
		}
		_, err = stdout.Write(data)
		return err
	default:
		return fmt.Errorf("--output = %q, want yaml or json", output)
	}
}

func writeConfigDiffText(stdout io.Writer, report configbundle.ConfigDiff) error {
	if len(report.Changes) == 0 {
		_, err := fmt.Fprintf(stdout, "%s has no effective changes for node %s\n", report.AfterCluster, report.Node)
		return err
	}
	w := newTable(stdout)
	w.row("PATH", "CLASSIFICATION", "REQUIRED OPERATION")
	for _, change := range report.Changes {
		w.row(change.Path, change.Classification, change.RequiredOperation)
	}
	if err := w.flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(stdout, "Overall: %s\n", report.Classification.Overall)
	return err
}
