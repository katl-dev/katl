package agent

import (
	"log"

	"github.com/katl-dev/katl/internal/installer/configapply"
)

func repairPersistedManifests(root string) error {
	repaired, err := configapply.RepairPersistedManifests(root)
	if len(repaired) > 0 {
		log.Printf("removed management credentials from %d persisted manifests", len(repaired))
	}
	return err
}
