package generation

// bootKind is what a selection and the evidence of the running boot make of
// that boot. Confirmation, failure and activation switch on it and do not
// compare the selection's pointers again.
type bootKind uint8

const (
	bootTrial          bootKind = iota // the candidate of an armed trial
	bootPendingTarget                  // a target awaiting health without a bound trial, such as a first boot
	bootOffTarget                      // another generation while a target awaits health
	bootLivePromoted                   // the booted generation after a live promotion replaced it
	bootKept                           // a known-good boot that a consumed one-shot or a queued selection leaves unpublished
	bootRecovery                       // a known-good menu pick while recovery is required
	bootOneShot                        // a one-shot boot of a generation other than the default
	bootMenuRollback                   // the previous known-good picked from the boot menu
	bootFallbackReturn                 // back on the fallback after a failed trial
	bootFailedTrial                    // the failed candidate, still running after its fallback was selected
	bootSelected                       // the recorded manual target
	bootChanged                        // any other generation that is not yet recorded as booted
	bootRecorded                       // the recorded booted generation, with nothing above to tell apart
	bootUnrecorded                     // no evidence that the selection ever named this boot
)

// runningBoot is the evidence about a boot that its selection does not hold.
type runningBoot struct {
	generationID string // from the kernel command line
	knownGood    bool   // the generation has passed boot health
	trialBound   bool   // an armed trial names this boot's generation
	livePromoted bool   // a live promotion ran on this boot
}

// classifyBoot returns the first kind that applies, in the order declared.
func classifyBoot(selection BootSelectionRecord, boot runningBoot) bootKind {
	id := boot.generationID
	atDefault := id == selection.DefaultGenerationID
	booted := selection.BootedGenerationID
	switch {
	case boot.trialBound:
		return bootTrial
	case selection.PendingHealthValidation:
		if selection.IsPendingBootTarget(id) {
			return bootPendingTarget
		}
		return bootOffTarget
	case boot.livePromoted && selection.ActiveGenerationID != "" && selection.ActiveGenerationID != id:
		return bootLivePromoted
	case id == booted && boot.knownGood &&
		(selection.BootedOneShot || selection.TargetBootGenerationID != "" && selection.TargetBootGenerationID != id):
		return bootKept
	case selection.RecoveryRequired && boot.knownGood && !atDefault && selection.TargetBootGenerationID == "":
		return bootRecovery
	case selection.OneShot && !atDefault:
		return bootOneShot
	case !atDefault && id == selection.PreviousKnownGoodGenerationID:
		return bootMenuRollback
	case selection.FailedBootGenerationID != "" && id != selection.FailedBootGenerationID &&
		atDefault && id == selection.PreviousKnownGoodGenerationID:
		return bootFallbackReturn
	case !atDefault && id == booted && id == selection.FailedBootGenerationID:
		return bootFailedTrial
	case id == selection.TargetBootGenerationID:
		return bootSelected
	case id != booted && (booted != "" ||
		atDefault && (id == selection.ActiveGenerationID || selection.OneShot || selection.BootedOneShot)):
		return bootChanged
	case id == booted:
		return bootRecorded
	default:
		return bootUnrecorded
	}
}
