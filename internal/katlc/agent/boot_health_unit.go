package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/katl-dev/katl/internal/boothealth"
	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/katlc/agentapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Server) bootHealthReader() boothealth.Reader {
	return boothealth.Reader{
		Root: s.Root,
		RunCommand: func(ctx context.Context, argv []string) ([]byte, error) {
			if s.RunBootHealthStatus == nil {
				return nil, errors.New("systemctl runner is unavailable")
			}
			result := s.RunBootHealthStatus(ctx, argv, nil)
			if result.Err == nil && result.ExitStatus != 0 {
				result.Err = fmt.Errorf("systemctl exited with status %d", result.ExitStatus)
			}
			return result.Stdout, result.Err
		},
		ReadNetwork:     s.readManagementNetwork,
		ReadStateVolume: s.readStateVolume,
		TPMCannotUnlock: s.tpmCannotUnlock,
	}
}

func (s *Server) nodeBootHealth(ctx context.Context) boothealth.Status {
	return s.bootHealthReader().Read(ctx)
}

// refuseAfterFailedActivation refuses to change what a node runs while this
// boot's generation activation has failed: activating or building on extensions
// and configuration that did not activate could record them as good. Staging
// configuration for the next boot stays available because that boot verifies
// the result before it becomes the default, and a host upgrade dry run stays
// available because it only plans.
func (s *Server) refuseAfterFailedActivation(ctx context.Context, req *agentapi.SubmitOperationRequest) error {
	staging := req.OperationKind == OperationKindGenerationStage && req.GetConfigApply().GetApplyMode() == generation.ApplyModeNextBoot
	changes := req.GetConfigApply() != nil && !staging ||
		req.GetKubeadmControlPlaneConfig() != nil || req.GetKubernetesSysextUpdate() != nil ||
		req.GetBootstrap() != nil || req.GetHostUpgrade() != nil && !req.DryRun
	if !changes || s.nodeBootHealth(ctx).ActivationFailure == "" {
		return nil
	}
	return status.Error(codes.FailedPrecondition, s.bootHealthReader().ActivationGuidance())
}

// Boot health normally settles seconds after the agent starts. An unproven
// boot can wait 90 seconds for the management network, and the settle target
// stops waiting after 10 minutes.
var (
	bootHealthAdmissionWait     = 5 * time.Minute
	bootHealthAdmissionInterval = 250 * time.Millisecond
	bootHealthReplyMargin       = 2 * time.Second
)

// awaitBootHealth holds a mutation until boot health settles for this boot.
// Boot health rejects a boot whose pending trial changed underneath it and
// resets the default to the booted generation, so a mutation admitted earlier
// could trigger recovery or undo a live promotion. Boot health settles with
// any result, including when it cannot run, so a broken boot never blocks the
// mutations that repair it. It also settles when the boot begins waiting for
// a missing management link; a mutation that commits during that wait
// withdraws it, so the late link never confirms over the mutation.
func (s *Server) awaitBootHealth(ctx context.Context) error {
	deadline := time.Now().Add(bootHealthAdmissionWait)
	// Reply before the caller's deadline so it sees why it was refused.
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Add(-bootHealthReplyMargin).Before(deadline) {
		deadline = callerDeadline.Add(-bootHealthReplyMargin)
	}
	reader := s.bootHealthReader()
	for reader.Settling(ctx) {
		if !time.Now().Before(deadline) {
			return status.Error(codes.Unavailable, "node is completing boot health for this boot; retry when `katlctl node status` no longer reports health pending")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(bootHealthAdmissionInterval):
		}
	}
	return nil
}
