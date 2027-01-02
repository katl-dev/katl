package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/katlosimage"
	"github.com/katl-dev/katl/internal/installer/manifest"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// ReportRefusalEnv is set in the target planner's environment when the source
// wants a refused configuration recorded as a result. A target that predates it
// ignores the variable, and a source that does not set it gets the failure.
const ReportRefusalEnv = "KATL_REPORT_REFUSAL"

// refusalSetenv is the systemd-run argument that asks the target planner to
// report a refusal, or nil when the source did not ask.
func refusalSetenv(report bool) []string {
	if !report {
		return nil
	}
	return []string{"--setenv=" + ReportRefusalEnv + "=1"}
}

// ReportRefusalRequested reports whether the planner's environment, read
// through getenv, asks for a refusal as a result.
func ReportRefusalRequested(getenv func(string) string) bool {
	return getenv(ReportRefusalEnv) != ""
}

// reportableRefusal returns the refusal in err when the caller asked for
// refusals as results. Any other caller, including a released source, keeps
// the failed preparation.
func reportableRefusal(report bool, err error) *upgradeConfigRefusal {
	var refusal *upgradeConfigRefusal
	if report && errors.As(err, &refusal) {
		return refusal
	}
	return nil
}

// PreflightHostUpgrade runs target-owned generation planning against a private
// source snapshot. The caller mounts the verified image before sandboxing this
// process, so target code needs neither mount privileges nor device access.
func PreflightHostUpgrade(ctx context.Context, root, imageRoot, candidate, source, operationID, configPath string, reportRefusal bool) (generation.GenerationSpec, error) {
	payload, err := katlosimage.ResolveDirectory(ctx, imageRoot, manifest.KatlosImage{Role: katlosimage.RoleUpgrade})
	if err != nil {
		return generation.GenerationSpec{}, err
	}
	store, err := operation.NewStore(filepath.Join(runtimeRoot(root), "var/lib/katl/operations"))
	if err != nil {
		return generation.GenerationSpec{}, err
	}
	handoff, err := generation.ReadUpgradeHandoff(root, candidate)
	if err != nil {
		return generation.GenerationSpec{}, err
	}
	if handoff.OperationID != operationID || handoff.SourceGenerationID != source {
		return generation.GenerationSpec{}, fmt.Errorf("preflight inputs do not match the staged handoff")
	}
	if err := completeUpgradeSourceConfiguration(root, "/", source); err != nil {
		return generation.GenerationSpec{}, fmt.Errorf("complete upgrade source configuration: %w", err)
	}
	config, err := readHostUpgradeConfiguration(configPath, handoff.ConfigurationSHA256)
	if err != nil {
		return generation.GenerationSpec{}, err
	}
	executor := NewExecutor(root, store, "")
	executor.Now = func() time.Time { return handoff.CreatedAt }
	defer executor.Shutdown(context.Background())
	record := operation.OperationRecord{
		OperationID: operationID, ExpectedCurrentGenerationID: source,
		HostUpgradeRequest: &operation.HostUpgrade{CandidateGenerationID: candidate, ConfigYAML: config},
	}
	prepared, err := executor.planHostUpgradeWithHandoff(ctx, record, payload, true)
	if refusal := reportableRefusal(reportRefusal, err); refusal != nil {
		return generation.GenerationSpec{}, writeRefusedUpgradeResult(root, handoff, payload, refusal)
	}
	if err != nil {
		return generation.GenerationSpec{}, err
	}
	defer prepared.close()
	if err := commitPreparedHostUpgrade(ctx, root, handoff, payload, prepared.plan, prepared.extensions, prepared.records, prepared.indexes.Generated()); err != nil {
		return generation.GenerationSpec{}, err
	}
	if err := writePreparedUpgradeResult(root, handoff, prepared.plan.Spec, prepared.domains, prepared.extensions.actions, prepared.warnings, prepared.containerdRuntimes); err != nil {
		return generation.GenerationSpec{}, err
	}
	return prepared.plan.Spec, nil
}

func readHostUpgradeConfiguration(path, wantDigest string) (string, error) {
	if path == "" {
		if wantDigest != "" {
			return "", fmt.Errorf("target preparation configuration is missing")
		}
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	document := string(data)
	if hostUpgradeConfigurationDigest(document) != wantDigest {
		return "", fmt.Errorf("target preparation configuration does not match the staged handoff")
	}
	return document, nil
}

func hostUpgradeConfigurationDigest(document string) string {
	digest := sha256.Sum256([]byte(document))
	return hex.EncodeToString(digest[:])
}
