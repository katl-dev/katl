// Package vmtestlane defines the hosted VM scenario lanes.
package vmtestlane

// Lane is one VM job. Budget bounds the summed Seconds of its groups so no
// lane becomes the serial tail of a merge group.
type Lane struct {
	Name, Package string
	Budget        int
}

const laneBudget = 900

// All returns the parallel VM jobs per kernel flavour. The two-node group is one
// test that is longer than laneBudget, so its lane has a larger budget until
// #1089 moves the power-cut journey out of that test.
func All() []Lane {
	return []Lane{
		{"readdress", "./internal/vmtest/scenarios", laneBudget},
		{"two-node", "./internal/vmtest/scenarios", 1100},
		{"cluster", "./internal/vmtest/scenarios", laneBudget},
		{"config", "./internal/vmtest", laneBudget},
		{"lifecycle", "./internal/vmtest", laneBudget},
		{"encryption", "./internal/vmtest", laneBudget},
		{"routing", "./internal/vmtest/scenarios", laneBudget},
	}
}
