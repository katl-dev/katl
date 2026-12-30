package agent

import (
	"context"
	"sync"

	"github.com/katl-dev/katl/internal/installer/disk"
)

// stateTPMObservation is what the TPM answered when asked to open state. It is
// held in memory, so it never outlives the boot that was observed.
type stateTPMObservation struct {
	mu            sync.Mutex
	asked, failed bool
}

// forget makes the next read ask the TPM again.
func (o *stateTPMObservation) forget() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked = false
}

// tpmCannotUnlock asks the TPM to open the state partition on device once, and
// again after a credential change.
func (s *Server) tpmCannotUnlock(ctx context.Context, device string) bool {
	o := &s.stateTPM
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.asked {
		return o.failed
	}
	if s.encryptionCommands == nil {
		return false
	}
	unlocks := disk.Credentials{Commands: s.encryptionCommands}.TPMUnlocks(ctx, device)
	// A cancelled request says nothing about the TPM.
	if ctx.Err() != nil {
		return false
	}
	o.asked, o.failed = true, !unlocks
	return o.failed
}
