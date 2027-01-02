package scriptstest

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// mkosi adds its own SSH units to an extension image built over a root that has
// sshd but not systemd-ssh-generator, unless the profile turns that off.
func TestSysextProfilesAddNoSSHUnits(t *testing.T) {
	sysext := regexp.MustCompile(`(?m)^Format=sysext$`)
	never := regexp.MustCompile(`(?m)^Ssh=never$`)
	profiles, err := filepath.Glob(filepath.Join(repoRoot(t), "mkosi.profiles", "*", "mkosi.conf"))
	if err != nil {
		t.Fatal(err)
	}

	checked := 0
	for _, profile := range profiles {
		data, err := os.ReadFile(profile)
		if err != nil {
			t.Fatal(err)
		}
		if !sysext.Match(data) {
			continue
		}
		checked++
		if !never.Match(data) {
			t.Errorf("%s builds a sysext without Ssh=never", profile)
		}
	}
	if checked == 0 {
		t.Fatal("no sysext profile found")
	}
}
