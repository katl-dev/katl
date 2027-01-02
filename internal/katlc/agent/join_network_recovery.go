package agent

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/katl-dev/katl/internal/installer/bootstrapplan"
	"github.com/katl-dev/katl/internal/installer/operation"
)

// removeInterruptedJoinNetwork removes the network changes that an init or a
// control-plane join makes for kubeadm. The executor removes them when kubeadm
// returns, so an agent that stopped first leaves them until reboot. The caller
// holds the node mutation lock, so no running operation owns them.
func (e *Executor) removeInterruptedJoinNetwork(ctx context.Context) error {
	records, err := readableOperations(e.Store)
	if err != nil {
		return err
	}
	installs := []string{bootstrapplan.OperationKindInit, bootstrapplan.OperationKindJoinControlPlane}
	if !slices.ContainsFunc(records, func(record operation.OperationRecord) bool {
		return record.BootstrapRequest != nil && slices.Contains(installs, record.OperationKind) && !e.Store.Unstarted(record.OperationID)
	}) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := e.endpointLifecycleRunner()
	return errors.Join(removeManagedJoinRoutes(ctx, run), removeDirectAPIPath(ctx, e.Root, run))
}
