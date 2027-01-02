package manifest

import (
	"slices"
	"strings"
	"testing"
)

func TestEnabledUnitsValidation(t *testing.T) {
	for _, test := range []struct {
		name  string
		units []string
		masks []string
		want  string
	}{
		{name: "native", units: []string{"systemd-timesyncd.service", "backup.timer", "worker@one.service"}},
		{name: "template", units: []string{"worker@.service"}, want: "concrete"},
		{name: "option", units: []string{"--all"}, want: "concrete"},
		{name: "duplicate", units: []string{"backup.timer", "backup.timer"}, want: "duplicates"},
		{name: "protected", units: []string{"katlc-agent.service"}, want: "release-critical"},
		{name: "masked", units: []string{"backup.timer"}, masks: []string{"backup.timer"}, want: "conflicts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateHostConfiguration(HostConfiguration{EnabledUnits: test.units, MaskedUnits: test.masks}, false)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("error=%v, want %q", err, test.want)
			}
		})
	}
}

func TestDefaultTimeService(t *testing.T) {
	const timeSync = "systemd-timesyncd.service"
	for _, test := range []struct {
		name     string
		host     HostConfiguration
		provider string
		want     []string
	}{
		{name: "unconfigured", want: []string{timeSync}},
		// timesyncd stays listed: its mask applies only while the provider's
		// extension is mounted, and it keeps time when that is not.
		{name: "provider", provider: "chronyd.service", want: []string{"chronyd.service", timeSync}},
		{name: "timesyncd as the provider", provider: timeSync, want: []string{timeSync}},
		{name: "beside configured units", host: HostConfiguration{EnabledUnits: []string{"backup.timer"}}, want: []string{"backup.timer", timeSync}},
		{name: "listed", host: HostConfiguration{EnabledUnits: []string{timeSync}}, want: []string{timeSync}},
		{name: "masked", host: HostConfiguration{MaskedUnits: []string{timeSync}}},
		{name: "another unit masked", host: HostConfiguration{MaskedUnits: []string{"backup.timer"}}, want: []string{timeSync}},
	} {
		t.Run(test.name, func(t *testing.T) {
			activation := NodeConfig{HostConfiguration: test.host, TimeSync: TimeSync{Provider: test.provider}}.UnitActivation()
			if !slices.Equal(activation.Enabled, test.want) || len(activation.Required) != 0 {
				t.Fatalf("activation = %+v, want enabled %v and nothing required for boot health", activation, test.want)
			}
		})
	}
}

func TestTimeSyncValidation(t *testing.T) {
	const timeSync = "systemd-timesyncd.service"
	for _, test := range []struct {
		name     string
		provider string
		masked   []string
		want     string
	}{
		{name: "unset beside a masked timesyncd", masked: []string{timeSync}},
		{name: "service", provider: "chronyd.service"},
		{name: "timesyncd", provider: timeSync},
		{name: "timer", provider: "chrony.timer", want: "not a service unit name"},
		{name: "template", provider: "chronyd@.service", want: "not a service unit name"},
		{name: "managed by KatlOS", provider: "kubelet.service", want: "KatlOS manages"},
		{name: "masked", provider: "chronyd.service", masked: []string{"chronyd.service"}, want: `timeSync.provider "chronyd.service" is also in hostConfiguration.maskedUnits. Remove one`},
		{name: "beside a masked timesyncd", provider: "chronyd.service", masked: []string{timeSync}, want: `Remove "systemd-timesyncd.service" from hostConfiguration.maskedUnits`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := TimeSync{Provider: test.provider}.Validate(test.masked)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("Validate() = %v, want %q", err, test.want)
			}
		})
	}
}
