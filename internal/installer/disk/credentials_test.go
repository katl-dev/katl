package disk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/recoverykey"
)

const testDevice = "/dev/disk/by-diskseq/9-part4"

// luksVolume models a LUKS2 header as systemd-cryptenroll 262 changes it,
// observed against a software TPM.
type luksVolume struct {
	passwords []string
	// tpm holds the TPM generation each TPM credential was sealed to.
	tpm        []int
	currentTPM int
	noTPM      bool

	calls []string
	// failFrom makes that mutation and every later command fail, as when the
	// request is interrupted. Zero interrupts nothing.
	failFrom  int
	mutations int
	stopped   bool
	// lockout records the first mutation that left no credential that opens.
	lockout string
}

var errInterrupted = errors.New("interrupted")

func (v *luksVolume) tpmOpens() bool { return slices.Contains(v.tpm, v.currentTPM) }

func (v *luksVolume) mutate(what string, change func()) error {
	v.mutations++
	if v.failFrom != 0 && v.mutations >= v.failFrom {
		v.stopped = true
		return errInterrupted
	}
	change()
	if !v.tpmOpens() && len(v.passwords) == 0 && v.lockout == "" {
		v.lockout = what
	}
	return nil
}

func (v *luksVolume) Run(_ context.Context, name string, args ...string) error {
	v.calls = append(v.calls, name+" "+strings.Join(args, " "))
	if v.stopped {
		return errInterrupted
	}
	switch name {
	case "systemd-creds":
		if v.noTPM {
			return errors.New("no TPM2 device")
		}
		if slices.Contains(args, "decrypt") {
			sealed, err := os.ReadFile(args[len(args)-2])
			if err != nil {
				return err
			}
			return os.WriteFile(args[len(args)-1], sealed, 0o600)
		}
		plain, err := os.ReadFile(args[len(args)-2])
		if err != nil {
			return err
		}
		return os.WriteFile(args[len(args)-1], plain, 0o600)
	case "systemd-cryptenroll":
		if slices.Contains(args, "--wipe-slot=tpm2") && !slices.Contains(args, "--tpm2-device=auto") {
			return v.mutate("wipe tpm2", func() { v.tpm = nil })
		}
		if slices.Contains(args, "--unlock-tpm2-device=auto") {
			if !v.tpmOpens() {
				return errors.New("TPM key integrity check failed")
			}
			return nil
		}
	}
	return fmt.Errorf("unexpected command %s %q", name, args)
}

func (v *luksVolume) RunInput(_ context.Context, input, name string, args ...string) error {
	v.calls = append(v.calls, name+" "+strings.Join(args, " "))
	if v.stopped {
		return errInterrupted
	}
	switch name {
	case "systemd-cryptenroll":
		if !slices.Contains(v.passwords, input) {
			return fmt.Errorf("Unlocking via keyfile failed for %q", input)
		}
		// An existing TPM credential is kept, even one that no longer unlocks
		// and even when the same call asks to wipe it.
		if len(v.tpm) > 0 {
			return nil
		}
		return v.mutate("enroll tpm", func() { v.tpm = []int{v.currentTPM} })
	case "varlinkctl":
		var request passwordEnrolment
		if err := json.Unmarshal([]byte(input), &request); err != nil {
			return err
		}
		authorised := request.UnlockTPM2Device == "auto" && v.tpmOpens() ||
			request.UnlockPassword != "" && slices.Contains(v.passwords, request.UnlockPassword)
		if !authorised || request.Node != testDevice {
			return fmt.Errorf("io.systemd.CryptEnroll.PasswordIncorrect %s", input)
		}
		err := v.mutate("enroll password", func() {
			if slices.Contains(request.WipeTypes, "password") {
				v.passwords = nil
			}
			v.passwords = append(v.passwords, request.Password)
		})
		// A slow node answers after varlinkctl's default timeout, when the
		// change is already made.
		if err == nil && !slices.Contains(args, "--timeout=infinity") {
			return errors.New("Failed to issue io.systemd.CryptEnroll.Enroll() call: Timer expired")
		}
		return err
	}
	return fmt.Errorf("unexpected command %s %q", name, args)
}

func repeatedKey(t *testing.T, letter string) recoverykey.Key {
	t.Helper()
	group := strings.Repeat(letter, 8)
	key, err := recoverykey.Parse(strings.Repeat(group+"-", 7) + group)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func secret(key recoverykey.Key) string { return string(key.Secret()) }

// checkHeader requires that no mutation locked the volume and that no command
// carried a key in its arguments.
func checkHeader(t *testing.T, volume *luksVolume, keys ...recoverykey.Key) {
	t.Helper()
	if volume.lockout != "" {
		t.Errorf("%q left no credential that opens the volume", volume.lockout)
	}
	for _, key := range keys {
		for _, call := range volume.calls {
			if strings.Contains(call, secret(key)) {
				t.Errorf("a key is in the arguments of %q", call)
			}
		}
	}
}

func TestEnrollTPM(t *testing.T) {
	saved, other := repeatedKey(t, "c"), repeatedKey(t, "b")
	for _, test := range []struct {
		name            string
		tpm             []int
		keys            []recoverykey.Key
		opens           []int
		unlocks, change bool
	}{
		{name: "replaced TPM", tpm: []int{1}, keys: []recoverykey.Key{other, saved}, opens: []int{1}, unlocks: true, change: true},
		{name: "TPM already unlocks", tpm: []int{2}, keys: []recoverykey.Key{saved}, opens: []int{0}, unlocks: true},
		{name: "TPM unlocks and no key is saved", tpm: []int{2}, unlocks: true},
		{name: "no sent key opens", tpm: []int{1}, keys: []recoverykey.Key{other}},
		{name: "no TPM credential", keys: []recoverykey.Key{saved}, opens: []int{0}, unlocks: true, change: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			volume := &luksVolume{passwords: []string{secret(saved)}, tpm: slices.Clone(test.tpm), currentTPM: 2}
			credentials := Credentials{Commands: volume, KeyDir: t.TempDir()}

			got, err := credentials.EnrollTPM(t.Context(), testDevice, test.keys)

			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Opens, test.opens) || got.TPMUnlocks != test.unlocks || got.Changed != test.change {
				t.Fatalf("EnrollTPM() = %+v, want opens %v, unlocks %t, changed %t", got, test.opens, test.unlocks, test.change)
			}
			want := test.tpm
			if test.change {
				want = []int{2}
			}
			if !slices.Equal(volume.tpm, want) || len(volume.passwords) != 1 {
				t.Fatalf("header holds TPM credentials %v and %d passwords, want %v and 1", volume.tpm, len(volume.passwords), want)
			}
			if strings.Contains(got.Diagnostic, secret(other)) {
				t.Fatalf("diagnostic holds a key: %s", got.Diagnostic)
			}
			checkHeader(t, volume, saved, other)
		})
	}
}

func TestEnrollTPMConvergesAfterInterruption(t *testing.T) {
	saved := repeatedKey(t, "c")
	// Removing the dead credential and enrolling the TPM are its two
	// mutations.
	for failFrom := 1; failFrom <= 2; failFrom++ {
		volume := &luksVolume{passwords: []string{secret(saved)}, tpm: []int{1}, currentTPM: 2, failFrom: failFrom}
		credentials := Credentials{Commands: volume, KeyDir: t.TempDir()}
		if _, err := credentials.EnrollTPM(t.Context(), testDevice, []recoverykey.Key{saved}); err == nil {
			t.Fatalf("mutation %d: interrupted EnrollTPM() succeeded", failFrom)
		}

		volume.failFrom, volume.stopped = 0, false
		got, err := credentials.EnrollTPM(t.Context(), testDevice, []recoverykey.Key{saved})

		if err != nil || !got.TPMUnlocks || !slices.Equal(volume.tpm, []int{2}) || len(volume.passwords) != 1 {
			t.Fatalf("mutation %d: rerun = %+v, %v, TPM credentials %v, passwords %d", failFrom, got, err, volume.tpm, len(volume.passwords))
		}
		checkHeader(t, volume, saved)
	}
}

func TestEnrollTPMNeedsAUsableTPM(t *testing.T) {
	saved := repeatedKey(t, "c")
	volume := &luksVolume{passwords: []string{secret(saved)}, tpm: []int{1}, currentTPM: 2, noTPM: true}

	_, err := Credentials{Commands: volume, KeyDir: t.TempDir()}.EnrollTPM(t.Context(), testDevice, []recoverykey.Key{saved})

	if !errors.Is(err, ErrNoTPM) || volume.mutations != 0 {
		t.Fatalf("EnrollTPM() = %v after %d mutations, want ErrNoTPM and none", err, volume.mutations)
	}
}

func TestRotateRecoveryKey(t *testing.T) {
	old, next := repeatedKey(t, "c"), repeatedKey(t, "d")
	for _, test := range []struct {
		name    string
		tpm     int
		before  []recoverykey.Key
		current []recoverykey.Key
		changed bool
	}{
		{name: "TPM authorises with no saved key", tpm: 2, before: []recoverykey.Key{old}, changed: true},
		{name: "saved key authorises without the TPM", tpm: 1, before: []recoverykey.Key{old}, current: []recoverykey.Key{old}, changed: true},
		{name: "new key authorises after a lost reply", tpm: 1, before: []recoverykey.Key{next}, changed: true},
		{name: "nothing authorises", tpm: 1, before: []recoverykey.Key{old}},
	} {
		t.Run(test.name, func(t *testing.T) {
			volume := &luksVolume{tpm: []int{test.tpm}, currentTPM: 2}
			for _, key := range test.before {
				volume.passwords = append(volume.passwords, secret(key))
			}
			before := slices.Clone(volume.passwords)

			got, err := Credentials{Commands: volume}.RotateRecoveryKey(t.Context(), testDevice, next, test.current)

			if err != nil || got.Changed != test.changed {
				t.Fatalf("RotateRecoveryKey() = %+v, %v, want changed %t", got, err, test.changed)
			}
			want := before
			if test.changed {
				want = []string{secret(next)}
			}
			if !slices.Equal(volume.passwords, want) {
				t.Fatalf("header holds %d passwords, changed %t", len(volume.passwords), test.changed)
			}
			if strings.Contains(got.Diagnostic, secret(next)) || strings.Contains(got.Diagnostic, secret(old)) {
				t.Fatalf("diagnostic holds a key: %s", got.Diagnostic)
			}
			checkHeader(t, volume, old, next)
		})
	}
}

func TestRotateRecoveryKeyConvergesAfterInterruption(t *testing.T) {
	old, next := repeatedKey(t, "c"), repeatedKey(t, "d")
	// Enrolling the new key and removing the others are its two mutations.
	for failFrom := 1; failFrom <= 2; failFrom++ {
		volume := &luksVolume{passwords: []string{secret(old)}, tpm: []int{1}, currentTPM: 2, failFrom: failFrom}
		credentials := Credentials{Commands: volume}
		if got, err := credentials.RotateRecoveryKey(t.Context(), testDevice, next, []recoverykey.Key{old}); err == nil && got.Changed {
			t.Fatalf("mutation %d: interrupted rotation reports success", failFrom)
		}
		if !slices.Contains(volume.passwords, secret(old)) {
			t.Fatalf("mutation %d: the old key was removed before the rotation finished", failFrom)
		}

		volume.failFrom, volume.stopped = 0, false
		got, err := credentials.RotateRecoveryKey(t.Context(), testDevice, next, []recoverykey.Key{old})

		if err != nil || !got.Changed || !slices.Equal(volume.passwords, []string{secret(next)}) {
			t.Fatalf("mutation %d: rerun = %+v, %v, %d passwords", failFrom, got, err, len(volume.passwords))
		}
		checkHeader(t, volume, old, next)
	}
}

func TestCredentialChangesRefuseAMalformedKey(t *testing.T) {
	saved := repeatedKey(t, "c")
	volume := &luksVolume{passwords: []string{secret(saved)}, tpm: []int{1}, currentTPM: 2}
	credentials := Credentials{Commands: volume, KeyDir: t.TempDir()}

	_, enrollErr := credentials.EnrollTPM(t.Context(), testDevice, []recoverykey.Key{saved, {}})
	_, rotateErr := credentials.RotateRecoveryKey(t.Context(), testDevice, recoverykey.Key{}, []recoverykey.Key{saved})

	if enrollErr == nil || rotateErr == nil || len(volume.calls) != 0 {
		t.Fatalf("errors %v and %v after commands %q, want refusal before any", enrollErr, rotateErr, volume.calls)
	}
}
