package installer

import (
	"context"
	"errors"
	"os"
	"testing"

	installstatus "github.com/katl-dev/katl/internal/installer/status"
)

// katlctl marks a recovery key active from the volumes the installer reports,
// so they must be those of the attempt whose status is showing.
func TestRecordStepPublishesThisAttemptsEncryptedVolumes(t *testing.T) {
	ctx := context.Background()
	store := NewFileStateStore(t.TempDir())
	volume := installstatus.EncryptedVolume{Name: "data", LUKSUUID: "luks-data", Proved: []string{installstatus.ProvedRecoveryKey, installstatus.ProvedTPM2}}

	if err := recordStep(ctx, &Context{Store: store, encryptedVolumes: []installstatus.EncryptedVolume{volume}}, VerifyTarget); err != nil {
		t.Fatal(err)
	}
	got, err := store.LoadEncryptedVolumes(ctx)
	if err != nil || len(got) != 1 || got[0].Name != "data" || got[0].LUKSUUID != "luks-data" || len(got[0].Proved) != 2 {
		t.Fatalf("encrypted volumes = %+v, %v; want data with both proofs", got, err)
	}

	if err := recordStep(ctx, &Context{Store: store}, VerifyTarget); err != nil {
		t.Fatal(err)
	}
	if got, err := store.LoadEncryptedVolumes(ctx); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("after an attempt that encrypted nothing: %+v, %v; want none", got, err)
	}
}
