package main

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/katl-dev/katl/internal/installer/operation"
)

func runOperations(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "repair-journal" {
		return fmt.Errorf("operations command must be repair-journal")
	}
	return runRepairJournal(args[1:], stdout, stderr)
}

// runRepairJournal is the offline recovery for a node whose agent cannot start
// because of the known operation journal fork. It runs from installer media
// against the node's state volume.
func runRepairJournal(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("katlc operations repair-journal", flag.ContinueOnError)
	flags.SetOutput(stderr)
	stateMount := flags.String("state-mount", "", "mount point of the installed node's state volume (its /var)")
	plan := flags.Bool("plan", false, "report the operations with a known journal fork without changing anything")
	apply := flags.Bool("apply", false, "repair the operation named by --operation")
	operationID := flags.String("operation", "", "operation to repair with --apply")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if strings.TrimSpace(*stateMount) == "" {
		return fmt.Errorf("--state-mount is required")
	}
	if *plan == *apply {
		return fmt.Errorf("choose exactly one of --plan and --apply")
	}
	if *plan {
		if *operationID != "" {
			return fmt.Errorf("--operation applies only with --apply")
		}
		return printRepairPlan(*stateMount, stdout)
	}
	if strings.TrimSpace(*operationID) == "" {
		return fmt.Errorf("--apply requires --operation ID; run --plan to list the operations")
	}
	result, err := operation.ApplyJournalRepair(*stateMount, *operationID)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "node %s (%s)\noperation %s: %s\n", result.Node.Name, result.Node.MachineID, result.OperationID, result.Status)
	fmt.Fprintf(stdout, "removed entry %s is preserved under %s\n", result.Spurious, result.Evidence)
	fmt.Fprintf(stdout, "unmount the state volume and boot the node to start the agent\n")
	return nil
}

func printRepairPlan(stateMount string, stdout io.Writer) error {
	plan, err := operation.PlanJournalRepair(stateMount)
	if err != nil {
		return err
	}
	return writeRepairPlan(stdout, stateMount, plan)
}

func writeRepairPlan(stdout io.Writer, stateMount string, plan operation.JournalRepairPlan) error {
	fmt.Fprintf(stdout, "node %s (%s)\n", plan.Node.Name, plan.Node.MachineID)
	refused := 0
	for _, entry := range plan.Operations {
		switch entry.Status {
		case operation.RepairFork:
			fmt.Fprintf(stdout, "operation %s: known fork at sequence %d\n  keep   %s\n  remove %s\n  repair with: katlc operations repair-journal --state-mount %s --operation %s --apply\n", entry.OperationID, entry.Sequence, entry.Original, entry.Spurious, stateMount, entry.OperationID)
		case operation.RepairAlready:
			fmt.Fprintf(stdout, "operation %s: %s\n", entry.OperationID, operation.RepairAlready)
		default:
			refused++
			fmt.Fprintf(stdout, "operation %s: not repairable\n  files: %s\n  cause: %s\n", entry.OperationID, strings.Join(entry.Files, ", "), entry.Cause)
		}
	}
	if len(plan.Operations) == 0 {
		fmt.Fprintln(stdout, "no operation journal needs repair")
	}
	if refused > 0 {
		return fmt.Errorf("%d operation journals are not the known fork; nothing was changed, keep them for diagnosis", refused)
	}
	return nil
}
