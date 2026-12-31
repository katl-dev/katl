package status

// Phase is where an install attempt stands. It is the one reading of a
// record's State and DestructiveMutation: the installer, katlctl and the
// console switch on it.
type Phase int

const (
	// PhaseNone is a state that no installer attempt is in.
	PhaseNone Phase = iota
	// PhasePending is an installer that has not started installing.
	PhasePending
	PhaseInstalling
	// PhaseRebooting is a finished install whose reboot is scheduled.
	PhaseRebooting
	// PhaseFailedUnchanged is a failed attempt that left the disk as it found
	// it, so the installer can take another request.
	PhaseFailedUnchanged
	// PhaseFailedChanged is a failed attempt on a disk that was changed.
	PhaseFailedChanged
)

// PhaseOf reads a status state. destructiveMutation reports whether this
// installer boot has changed a disk.
func PhaseOf(state string, destructiveMutation bool) Phase {
	switch state {
	case StateWaitingForConfig, StateDebugHold:
		return PhasePending
	case StateRunning:
		return PhaseInstalling
	case StateRebootRequested:
		return PhaseRebooting
	case StateFailedAfterMutation:
		return PhaseFailedChanged
	case StateFailedBeforeMutation, StateInstallRefused:
		if destructiveMutation {
			return PhaseFailedChanged
		}
		return PhaseFailedUnchanged
	default:
		return PhaseNone
	}
}

func (r Record) Phase() Phase {
	return PhaseOf(r.State, r.DestructiveMutation)
}

func (p Phase) Failed() bool {
	return p == PhaseFailedUnchanged || p == PhaseFailedChanged
}

// Ended reports whether the attempt has its result.
func (p Phase) Ended() bool {
	return p == PhaseRebooting || p.Failed()
}
