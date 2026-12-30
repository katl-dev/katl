package disk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/katl/internal/recoverykey"
)

// CredentialRunner runs the host tools that change a volume's unlock
// credentials. Keys reach them only through RunInput, never as arguments.
type CredentialRunner interface {
	CommandRunner
	RunInput(ctx context.Context, input string, name string, args ...string) error
}

// Credentials changes the unlock credentials of an encrypted volume. Every
// change keeps a credential that has just been shown to open the volume, and
// rerunning an interrupted change converges.
type Credentials struct {
	Commands CredentialRunner
	KeyDir   string
}

// CredentialChange reports one change to a volume.
type CredentialChange struct {
	// Opens holds the indices of the sent keys that open the volume.
	Opens []int
	// TPMUnlocks reports that the TPM opens the volume.
	TPMUnlocks bool
	// Changed reports that a credential was replaced. With neither Changed nor
	// TPMUnlocks set, no sent key authorised the change, nothing was removed
	// and Diagnostic says what the last attempt reported.
	Changed    bool
	Diagnostic string
}

// TPMUnlocks reports whether the TPM opens device, as the next boot will ask it
// to. It enrols nothing into a volume whose TPM credential Katl enrolled.
func (c Credentials) TPMUnlocks(ctx context.Context, device string) bool {
	return c.proveTPM(ctx, device) == nil
}

func (c Credentials) proveTPM(ctx context.Context, device string) error {
	// With a TPM credential that unlocks, this enrols nothing.
	return c.Commands.Run(ctx, "systemd-cryptenroll", "--tpm2-device=auto", "--tpm2-pcrs=", "--unlock-tpm2-device=auto", device)
}

// EnrollTPM makes the TPM open device. It leaves a TPM credential that already
// does, and otherwise replaces it once one of keys has opened the volume.
func (c Credentials) EnrollTPM(ctx context.Context, device string, keys []recoverykey.Key) (CredentialChange, error) {
	var change CredentialChange
	if err := validateKeys(keys...); err != nil {
		return change, err
	}
	// After this, a failure to unlock means a wrong credential rather than a
	// TPM that cannot be used.
	if err := (DiskExecutor{Commands: c.Commands, KeyDir: c.KeyDir}).checkTPM(ctx); err != nil {
		return change, fmt.Errorf("%w: %w", ErrNoTPM, err)
	}

	// --tpm2-pcrs= binds the credential to the TPM alone, as at installation.
	enroll := []string{"--tpm2-device=auto", "--tpm2-pcrs=", "--unlock-key-file=/dev/stdin", device}
	alreadyUnlocked := c.TPMUnlocks(ctx, device)

	// Enrolling with a key proves that it opens the volume. It enrols only
	// when the volume has no TPM credential.
	var refusal error
	for i, key := range keys {
		if err := c.Commands.RunInput(ctx, string(key.Secret()), "systemd-cryptenroll", enroll...); err != nil {
			refusal = redact(err, keys...)
			continue
		}
		change.Opens = append(change.Opens, i)
	}
	if alreadyUnlocked {
		change.TPMUnlocks = true
		return change, nil
	}
	if err := ctx.Err(); err != nil {
		return change, err
	}
	if c.TPMUnlocks(ctx, device) {
		change.TPMUnlocks, change.Changed = true, true
		return change, nil
	}
	if len(change.Opens) == 0 {
		if refusal != nil {
			change.Diagnostic = refusal.Error()
		}
		return change, nil
	}

	// The volume still holds a TPM credential that does not unlock. Enrolling
	// over it in one call reports success and keeps it, so it is wiped first,
	// which only a proved recovery key makes safe.
	if err := c.Commands.Run(ctx, "systemd-cryptenroll", "--wipe-slot=tpm2", device); err != nil {
		return change, fmt.Errorf("remove the TPM credential that does not unlock: %w", err)
	}
	proved := keys[change.Opens[0]]
	if err := c.Commands.RunInput(ctx, string(proved.Secret()), "systemd-cryptenroll", enroll...); err != nil {
		return change, fmt.Errorf("enroll the TPM: %w", redact(err, keys...))
	}
	if err := c.proveTPM(ctx, device); err != nil {
		return change, fmt.Errorf("unlock with the new TPM credential: %w", err)
	}
	change.TPMUnlocks, change.Changed = true, true
	return change, nil
}

type passwordEnrolment struct {
	Node             string   `json:"node"`
	Mechanism        string   `json:"mechanism"`
	Password         string   `json:"password"`
	UnlockPassword   string   `json:"unlockPassword,omitempty"`
	UnlockTPM2Device string   `json:"unlockTpm2Device,omitempty"`
	WipeTypes        []string `json:"wipeTypes,omitempty"`
}

// RotateRecoveryKey makes newKey the only recovery key of device. The TPM
// authorises the change, or else one of current, or newKey itself after an
// interrupted change.
func (c Credentials) RotateRecoveryKey(ctx context.Context, device string, newKey recoverykey.Key, current []recoverykey.Key) (CredentialChange, error) {
	var change CredentialChange
	all := append(append([]recoverykey.Key(nil), current...), newKey)
	if err := validateKeys(all...); err != nil {
		return change, err
	}
	enrol := func(request passwordEnrolment) error {
		request.Node, request.Mechanism, request.Password = device, "password", string(newKey.Secret())
		parameters, err := json.Marshal(request)
		if err != nil {
			return err
		}
		// The Varlink API takes keys as parameters, read from standard input.
		// Deriving the new key's slot can outlast varlinkctl's 45s default on a
		// slow node, so only ctx bounds the call.
		return redact(c.Commands.RunInput(ctx, string(parameters), "varlinkctl", "--timeout=infinity", "call", "/usr/bin/systemd-cryptenroll", "io.systemd.CryptEnroll.Enroll"), all...)
	}

	unlocks := []passwordEnrolment{{UnlockTPM2Device: "auto"}}
	for _, key := range all {
		unlocks = append(unlocks, passwordEnrolment{UnlockPassword: string(key.Secret())})
	}
	var refusal error
	for _, unlock := range unlocks {
		if refusal = enrol(unlock); refusal == nil {
			break
		}
		if err := ctx.Err(); err != nil {
			return change, err
		}
	}
	if refusal != nil {
		change.Diagnostic = refusal.Error()
		return change, nil
	}

	// Unlocking with the new key proves it before any other key is removed.
	if err := enrol(passwordEnrolment{UnlockPassword: string(newKey.Secret()), WipeTypes: []string{"password"}}); err != nil {
		return change, fmt.Errorf("remove the old recovery key: %w", err)
	}
	change.Changed = true
	return change, nil
}

func validateKeys(keys ...recoverykey.Key) error {
	for _, key := range keys {
		if _, err := recoverykey.Parse(string(key.Secret())); err != nil {
			return err
		}
	}
	return nil
}

// redact removes keys from the text of a tool's error.
func redact(err error, keys ...recoverykey.Key) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	for _, key := range keys {
		text = strings.ReplaceAll(text, string(key.Secret()), "[redacted]")
	}
	return errors.New(text)
}
