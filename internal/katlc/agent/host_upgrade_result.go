package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/configapply"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
)

// preparedUpgradeResult is the source-to-target preparation ABI. Its validated
// fields bind the opaque input, boot selection, and candidate tree. Changed
// domains are target-owned, informational plan output.
type preparedUpgradeResult struct {
	Version               int                                  `json:"version"`
	OperationID           string                               `json:"operationID"`
	SourceGenerationID    string                               `json:"sourceGenerationID"`
	CandidateGenerationID string                               `json:"candidateGenerationID"`
	ImageSHA256           string                               `json:"imageSHA256"`
	ConfigurationSHA256   string                               `json:"configurationSHA256,omitempty"`
	RuntimeVersion        string                               `json:"runtimeVersion"`
	RuntimeArtifactSHA256 string                               `json:"runtimeArtifactSHA256"`
	RootSlot              string                               `json:"rootSlot"`
	RootPartitionUUID     string                               `json:"rootPartitionUUID"`
	UKIPath               string                               `json:"ukiPath"`
	LoaderEntryPath       string                               `json:"loaderEntryPath"`
	CandidateSHA256       string                               `json:"candidateSHA256"`
	ChangedDomains        []string                             `json:"changedDomains,omitempty"`
	DomainActions         []generation.ConfigApplyDomainAction `json:"domainActions,omitempty"`
	// Refusal is set instead of a candidate when the target refused the
	// configuration. The domains and actions then describe what it refused.
	Refusal        string   `json:"refusal,omitempty"`
	RefusedDomains []string `json:"refusedDomains,omitempty"`
	// Warnings are target-owned, informational plan output. A source release
	// that predates them ignores the field.
	Warnings []string `json:"warnings,omitempty"`
	// ContainerdRuntimes is target-owned, informational plan output like
	// Warnings.
	ContainerdRuntimes []configapply.RuntimeField `json:"containerdRuntimes,omitempty"`
}

const preparedUpgradeResultVersion = 1

func preparedUpgradeResultPath(root, candidate string) string {
	return filepath.Join(runtimeRoot(root), "var/lib/katl/upgrade-handoffs", candidate, "prepare-result.json")
}

func writePreparedUpgradeResult(root string, handoff generation.UpgradeHandoff, spec generation.GenerationSpec, changedDomains []string, actions []generation.ConfigApplyDomainAction, warnings []string, runtimes []configapply.RuntimeField) error {
	dir, err := generation.GenerationDir(root, handoff.CandidateGenerationID)
	if err != nil {
		return err
	}
	digest, err := generation.DigestDirectory(dir)
	if err != nil {
		return fmt.Errorf("digest prepared candidate: %w", err)
	}
	result := preparedUpgradeResult{
		Version: preparedUpgradeResultVersion, OperationID: handoff.OperationID,
		SourceGenerationID: handoff.SourceGenerationID, CandidateGenerationID: handoff.CandidateGenerationID,
		ImageSHA256: handoff.ImageSHA256, ConfigurationSHA256: handoff.ConfigurationSHA256, RuntimeVersion: spec.RuntimeVersion,
		RuntimeArtifactSHA256: spec.Root.RuntimeArtifactSHA256,
		RootSlot:              handoff.RootSlot, RootPartitionUUID: handoff.RootPartitionUUID,
		UKIPath: handoff.UKIPath, LoaderEntryPath: handoff.LoaderEntryPath,
		CandidateSHA256: digest, ChangedDomains: changedDomains, DomainActions: actions,
		Warnings:           warnings,
		ContainerdRuntimes: runtimes,
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(preparedUpgradeResultPath(root, handoff.CandidateGenerationID), append(data, '\n'), 0o600)
}

// writeRefusedUpgradeResult records that the target refused the configuration.
// No candidate exists, so the result binds only the verified inputs.
func writeRefusedUpgradeResult(root string, handoff generation.UpgradeHandoff, payload katlosimage.Payload, refusal *upgradeConfigRefusal) error {
	result := preparedUpgradeResult{
		Version: preparedUpgradeResultVersion, OperationID: handoff.OperationID,
		SourceGenerationID: handoff.SourceGenerationID, CandidateGenerationID: handoff.CandidateGenerationID,
		ImageSHA256: handoff.ImageSHA256, ConfigurationSHA256: handoff.ConfigurationSHA256, RuntimeVersion: payload.Index.Version,
		RuntimeArtifactSHA256: payload.Runtime.SHA256,
		RootSlot:              handoff.RootSlot, RootPartitionUUID: handoff.RootPartitionUUID,
		UKIPath: handoff.UKIPath, LoaderEntryPath: handoff.LoaderEntryPath,
		ChangedDomains: refusal.domains, DomainActions: refusal.actions, Refusal: refusal.message, RefusedDomains: refusal.refused,
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(preparedUpgradeResultPath(root, handoff.CandidateGenerationID), append(data, '\n'), 0o600)
}

func readPreparedUpgradeResult(root string, handoff generation.UpgradeHandoff, payload katlosimage.Payload) (preparedUpgradeResult, error) {
	data, err := os.ReadFile(preparedUpgradeResultPath(root, handoff.CandidateGenerationID))
	if err != nil {
		return preparedUpgradeResult{}, fmt.Errorf("read target preparation result: %w", err)
	}
	var result preparedUpgradeResult
	if err := json.Unmarshal(data, &result); err != nil {
		return preparedUpgradeResult{}, fmt.Errorf("decode target preparation result: %w", err)
	}
	if result.Version != preparedUpgradeResultVersion {
		return preparedUpgradeResult{}, fmt.Errorf("unsupported target preparation ABI version %d", result.Version)
	}
	if result.OperationID != handoff.OperationID || result.SourceGenerationID != handoff.SourceGenerationID || result.CandidateGenerationID != handoff.CandidateGenerationID ||
		result.ImageSHA256 != handoff.ImageSHA256 || result.ConfigurationSHA256 != handoff.ConfigurationSHA256 || result.RuntimeVersion != payload.Index.Version || result.RuntimeArtifactSHA256 != payload.Runtime.SHA256 ||
		result.RootSlot != handoff.RootSlot || !strings.EqualFold(result.RootPartitionUUID, handoff.RootPartitionUUID) ||
		result.UKIPath != handoff.UKIPath || result.LoaderEntryPath != handoff.LoaderEntryPath {
		return preparedUpgradeResult{}, fmt.Errorf("target preparation result changed the verified boot contract")
	}
	if result.Refusal != "" {
		return result, nil
	}
	if len(result.CandidateSHA256) != 64 {
		return preparedUpgradeResult{}, fmt.Errorf("target preparation result has no candidate digest")
	}
	dir, err := generation.GenerationDir(root, handoff.CandidateGenerationID)
	if err != nil {
		return preparedUpgradeResult{}, err
	}
	for _, name := range []string{"spec.json", "status.json"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return preparedUpgradeResult{}, fmt.Errorf("target preparation produced no regular %s", name)
		}
	}
	digest, err := generation.DigestDirectory(dir)
	if err != nil {
		return preparedUpgradeResult{}, err
	}
	if digest != result.CandidateSHA256 {
		return preparedUpgradeResult{}, fmt.Errorf("target preparation candidate digest mismatch")
	}
	return result, nil
}
