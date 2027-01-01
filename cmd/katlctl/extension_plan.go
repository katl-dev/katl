package main

import (
	"fmt"
	"io"

	"github.com/katl-dev/katl/internal/extensionprovenance"
	"github.com/katl-dev/katl/internal/installer/configbundle"
)

const releaseOwnedVerdict = "release-owned"

// extensionPlanEntry is the admission of one extension selection on one node as
// the operator sees it.
type extensionPlanEntry struct {
	Node       string `json:"node"`
	Repository string `json:"repository"`
	Digest     string `json:"digest,omitempty"`
	// Verdict is a provenance verdict, or release-owned for a selection that the
	// release manifest binds.
	Verdict    string `json:"verdict"`
	Reverified bool   `json:"reverified,omitempty"`
	Reason     string `json:"reason,omitempty"`
	// Sources are systemExtensionPolicy.sources entries that would let an
	// attestation of an unsigned selection verify.
	Sources []extensionprovenance.Source `json:"sources,omitempty"`
	// Recorded is whether the node stores the verdict.
	Recorded          *bool  `json:"recorded,omitempty"`
	NotRecordedReason string `json:"notRecordedReason,omitempty"`
}

// extensionPlanEntries describes node's admissions. recorded is whether its
// agent is sent the records.
func extensionPlanEntries(report []configbundle.ExtensionReportEntry, node string, recorded bool) []extensionPlanEntry {
	var entries []extensionPlanEntry
	for _, admitted := range report {
		if admitted.Node != node {
			continue
		}
		entry := extensionVerdictEntry(admitted)
		if admitted.Record != nil {
			entry.Recorded = &recorded
			if !recorded {
				entry.NotRecordedReason = fmt.Sprintf("not recorded: %s runs a release without extension admission; upgrade %s to record it", node, node)
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// compiledExtensionEntries describes the admissions of a compilation, which has
// no node to say whether it stores them.
func compiledExtensionEntries(report []configbundle.ExtensionReportEntry) []extensionPlanEntry {
	var entries []extensionPlanEntry
	for _, admitted := range report {
		entries = append(entries, extensionVerdictEntry(admitted))
	}
	return entries
}

func extensionVerdictEntry(admitted configbundle.ExtensionReportEntry) extensionPlanEntry {
	entry := extensionPlanEntry{Node: admitted.Node, Repository: admitted.Repository, Verdict: releaseOwnedVerdict}
	record := admitted.Record
	if record == nil {
		return entry
	}
	entry.Digest = record.OCIManifestDigest
	entry.Verdict = string(record.Verdict)
	entry.Reverified = admitted.Reverified
	if record.Verdict != extensionprovenance.Verified {
		entry.Reason = record.ReasonLine()
		entry.Sources = admitted.Hints
	}
	return entry
}

func writeExtensionPlan(out io.Writer, entries []extensionPlanEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(out, "EXTENSIONS"); err != nil {
		return err
	}
	table := newTable(out)
	table.row("NODE", "REPOSITORY", "DIGEST", "VERDICT")
	for _, entry := range entries {
		verdict := entry.Verdict
		if entry.Reverified {
			verdict += " (re-verified)"
		}
		table.row(entry.Node, entry.Repository, firstNonEmpty(entry.Digest, "-"), verdict)
	}
	if err := table.flush(); err != nil {
		return err
	}
	for _, entry := range entries {
		subject := entry.Node + ": " + entry.Repository
		if entry.Reason != "" {
			if _, err := fmt.Fprintf(out, "%s is %s: %s\n", subject, entry.Verdict, entry.Reason); err != nil {
				return err
			}
		}
		for _, source := range entry.Sources {
			if _, err := fmt.Fprintf(out, "%s: to accept its attestation, add to systemExtensionPolicy.sources: {repository: %s, github: %s}\n", subject, source.Repository, source.GitHub); err != nil {
				return err
			}
		}
		if entry.NotRecordedReason != "" {
			if _, err := fmt.Fprintf(out, "%s: %s\n", subject, entry.NotRecordedReason); err != nil {
				return err
			}
		}
	}
	return nil
}
