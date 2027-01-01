package agent

import "log"

// startupRepair converges state that earlier versions persisted differently.
// A repair is idempotent, writes nothing when the state has converged and takes
// the lock its own writes need.
type startupRepair struct {
	name string
	run  func(root string) error
}

// startupRepairs run in this order before the agent opens its operation store.
var startupRepairs = []startupRepair{
	{"restrict stored kubeadm input", tightenKubeadmInputModes},
	{"remove management credentials from persisted manifests", repairPersistedManifests},
	{"remove peer kubeconfigs of stopped upgrades", removePeerKubeconfigs},
}

// runStartupRepairs is the one place that decides when repairs run and how a
// failure is reported. A failed repair never keeps the agent from serving, so
// an operator can still reach it, and never skips the repairs after it.
func runStartupRepairs(root string) {
	for _, repair := range startupRepairs {
		if err := repair.run(root); err != nil {
			log.Printf("startup repair %q: %v", repair.name, err)
		}
	}
}
