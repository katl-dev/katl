package configapply

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/generation"
	"github.com/katl-dev/katl/internal/installer/manifest"
)

// mergedGenerationRoot is a root whose confext supplied the configured target.
func mergedGenerationRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "katl-configured-units.target"), []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestSystemdBootTransaction(t *testing.T) {
	node := manifest.NodeConfig{
		HostConfiguration: manifest.HostConfiguration{EnabledUnits: []string{"systemd-timesyncd.service"}},
		SystemExtensions: []manifest.SystemExtension{{Units: []manifest.SystemExtensionUnit{
			{Name: "optional.service", Enable: true},
			{Name: "required.service", Enable: true, RequiredForBootHealth: true},
		}}},
	}
	target := effectiveHostConfiguration(node).Sets["systemd activation"].Files
	want := "[Unit]\nDescription=Configured Katl systemd units\nDefaultDependencies=no\nWants=optional.service required.service systemd-timesyncd.service\nRequires=required.service\nAfter=required.service\n"
	if len(target) != 1 || target[0].Path != "/etc/systemd/system/katl-configured-units.target" || *target[0].Content != want {
		t.Fatalf("configured target files = %#v, want:\n%s", target, want)
	}

	plan, err := PrepareSystemdActivation(context.Background(), mergedGenerationRoot(t), node, nil, &fakeCommandRunner{})
	if err != nil {
		t.Fatal(err)
	}
	var starts int
	for _, command := range plan.Commands {
		if len(command.Argv) > 1 && command.Argv[1] == "start" {
			starts++
			if strings.Join(command.Argv, " ") != "systemctl start --no-block katl-configured-units.target" {
				t.Fatalf("start transaction = %v", command.Argv)
			}
		}
	}
	if starts != 1 {
		t.Fatalf("got %d start transactions, want native dependency ordering in one", starts)
	}
}

// Boot health checks the configured target, so activation must start it even
// when no unit is enabled.
func TestEmptyBootActivationStartsTarget(t *testing.T) {
	node := manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{MaskedUnits: []string{"systemd-timesyncd.service"}}}
	plan, err := PrepareSystemdActivation(t.Context(), mergedGenerationRoot(t), node, nil, &fakeCommandRunner{})
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, command := range plan.Commands {
		got = append(got, strings.Join(command.Argv, " "))
	}
	if want := []string{"systemctl start --no-block katl-configured-units.target"}; !slices.Equal(got, want) {
		t.Fatalf("commands = %q, want %q", got, want)
	}
}

func TestBootActivationRejectsGenerationWithoutTarget(t *testing.T) {
	root := t.TempDir()
	node := manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{EnabledUnits: []string{"systemd-timesyncd.service"}}}

	_, err := PrepareSystemdActivation(t.Context(), root, node, nil, &fakeCommandRunner{})
	if err == nil || !strings.Contains(err.Error(), "older than v2026.10.0") {
		t.Fatalf("error = %v, want unsupported generation guidance", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "run")); !os.IsNotExist(statErr) {
		t.Fatalf("activation wrote runtime state for an unsupported generation: %v", statErr)
	}
}

func TestSystemdFilesApplyLive(t *testing.T) {
	for _, file := range []string{"example.service", "example.service.d/override.conf", "example.timer", "example@one.service.d/site.conf"} {
		t.Run(file, func(t *testing.T) {
			content := "[Unit]\nDescription=Updated\n"
			desired := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
				"unit": {Files: []manifest.HostConfigurationFile{{Path: "/etc/systemd/system/" + file, Content: &content}}},
			}}
			plan := planHostConfigurationChange(manifest.HostConfiguration{}, desired, t.TempDir())
			if !plan.Live || !strings.Contains(plan.Message, "try-restart systemd unit") {
				t.Fatalf("plan = %#v", plan)
			}
		})
	}
}

func TestLiveUnitsShareStartTransaction(t *testing.T) {
	content := "[Service]\nEnvironment=VALUE=new\n"
	desired := manifest.HostConfiguration{
		EnabledUnits: []string{"a-new.service"},
		Sets: map[string]manifest.HostConfigurationSet{"units": {Files: []manifest.HostConfigurationFile{
			{Path: "/etc/systemd/system/z-existing.service.d/env.conf", Content: &content},
			{Path: "/etc/systemd/system/stopped.service.d/env.conf", Content: &content},
		}}},
	}
	host := planHostConfigurationChange(manifest.HostConfiguration{}, desired, t.TempDir())
	plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
	runner := &fakeCommandRunner{results: map[string]CommandResult{
		"systemd-state-a-new.service":      {Stdout: "inactive"},
		"systemd-state-stopped.service":    {Stdout: "inactive"},
		"systemd-state-z-existing.service": {Stdout: "active"},
		"systemd-unit-load-a-new.service":  {Stdout: "loaded"},
		"systemd-units-stop-for-restart":   {Stdout: "katl-systemd-transaction-complete"},
		"systemd-units-restart":            {Stdout: "katl-systemd-transaction-complete"},
	}}
	_, _, err := (Executor{Runner: runner, Activator: &fakeActivator{}, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)
	if err != nil {
		t.Fatal(err)
	}
	var jobs []Command
	for _, command := range runner.commands {
		if len(command.Argv) > 0 && command.Argv[0] == "systemd-run" {
			jobs = append(jobs, command)
		}
	}
	if len(jobs) != 2 || !slices.Contains(jobs[0].Argv, "--property=Conflicts=a-new.service z-existing.service") || !slices.Contains(jobs[1].Argv, "--property=Requires=a-new.service z-existing.service") || !slices.Contains(jobs[1].Argv, "--property=After=a-new.service z-existing.service") {
		t.Fatalf("jobs = %v; stop/start groups must honour ordering and exclude inactive units", jobs)
	}
}

func TestFailedEnablementRestoresStoppedUnit(t *testing.T) {
	host := planHostConfigurationChange(manifest.HostConfiguration{}, manifest.HostConfiguration{EnabledUnits: []string{"example.service"}}, t.TempDir())
	plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
	runner := &fakeCommandRunner{results: map[string]CommandResult{
		"systemd-state-example.service":     {Stdout: "inactive"},
		"systemd-unit-load-example.service": {Stdout: "loaded"},
		"systemd-units-restart":             {ExitStatus: 1, Stderr: "start failed"},
	}}
	activator := &fakeActivator{}
	status, _, err := (Executor{Runner: runner, Activator: activator, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)
	if err == nil || !strings.Contains(err.Error(), "start failed") {
		t.Fatalf("error = %v", err)
	}
	if status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionPassed {
		t.Fatalf("rollback = %#v", status.Rollback)
	}
	var stops, disables, starts int
	for _, command := range runner.commands {
		switch strings.Join(command.Argv, " ") {
		case "systemctl stop example.service":
			stops++
		case "systemctl --runtime --no-reload disable example.service":
			disables++
		case "systemctl restart example.service":
			starts++
		}
	}
	if stops != 1 || disables != 1 || starts != 1 {
		t.Fatalf("stops=%d disables=%d starts=%d; failed new unit must end stopped and disabled", stops, disables, starts)
	}
}

func TestCancelledApplyStillRollsBack(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
	host := planHostConfigurationChange(manifest.HostConfiguration{}, manifest.HostConfiguration{EnabledUnits: []string{"example.service"}}, t.TempDir())
	runner := &fakeCommandRunner{results: map[string]CommandResult{
		"systemd-state-example.service":     {Stdout: "inactive"},
		"systemd-unit-load-example.service": {Stdout: "loaded"},
	}}
	cancelling := commandRunnerFunc(func(ctx context.Context, command Command) (CommandResult, error) {
		if command.Name == "systemd-units-restart" {
			cancel()
		}
		if err := ctx.Err(); err != nil {
			return CommandResult{}, err
		}
		return runner.Run(ctx, command)
	})
	status, _, err := (Executor{Runner: cancelling, Activator: &fakeActivator{}, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(ctx, plan)
	if !errors.Is(err, context.Canceled) || status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionPassed {
		t.Fatalf("status=%#v error=%v", status, err)
	}
}

type commandRunnerFunc func(context.Context, Command) (CommandResult, error)

func (run commandRunnerFunc) Run(ctx context.Context, command Command) (CommandResult, error) {
	return run(ctx, command)
}

func TestBootNotificationsWaitForExtensions(t *testing.T) {
	node := manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"services": {Notify: manifest.HostConfigurationNotifications{Systemd: []manifest.HostConfigurationSystemdNotification{
			{Unit: "early.service", Action: "try-restart"},
			{Unit: "late.service", Action: "restart"},
		}}},
	}}}
	// Nothing to enable, so the plan holds only the notifications.
	node.HostConfiguration.MaskedUnits = []string{"systemd-timesyncd.service"}
	runner := commandRunnerFunc(func(_ context.Context, command Command) (CommandResult, error) {
		state := "active"
		if slices.Contains(command.Argv, "late.service") {
			state = "activating"
		}
		return CommandResult{Stdout: state}, nil
	})
	plan, err := PrepareSystemdActivation(t.Context(), mergedGenerationRoot(t), node, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 2 || strings.Join(plan.Commands[0].Argv, " ") != "systemctl restart early.service" {
		t.Fatalf("boot notification commands = %#v", plan.Commands)
	}
}

func TestBootDerivesSystemdComponentNotification(t *testing.T) {
	content := "[Journal]\nSystemMaxUse=2G\n"
	node := manifest.NodeConfig{HostConfiguration: testHostConfiguration(
		"journal", "/etc/systemd/journald.conf.d/80-home-lab.conf", content,
	)}
	// Nothing to enable, so the plan holds only the notification.
	node.HostConfiguration.MaskedUnits = []string{"systemd-timesyncd.service"}
	runner := commandRunnerFunc(func(_ context.Context, command Command) (CommandResult, error) {
		switch {
		case command.Name == "systemd-state-systemd-journald.service":
			return CommandResult{Stdout: "active"}, nil
		case strings.HasSuffix(command.Name, "-CanReload"):
			return CommandResult{Stdout: "yes"}, nil
		default:
			return CommandResult{}, nil
		}
	})
	plan, err := PrepareSystemdActivation(t.Context(), mergedGenerationRoot(t), node, nil, runner)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Commands) != 2 || strings.Join(plan.Commands[0].Argv, " ") != "systemctl reload systemd-journald.service" {
		t.Fatalf("boot component commands = %#v", plan.Commands)
	}
}

func TestDerivedSystemdComponentNotificationLeavesInactiveUnitStopped(t *testing.T) {
	content := "[Time]\nNTP=192.0.2.123\n"
	host := planHostConfigurationChange(manifest.HostConfiguration{}, testHostConfiguration(
		"time", "/etc/systemd/timesyncd.conf.d/80-site.conf", content,
	), t.TempDir())
	runner := commandRunnerFunc(func(_ context.Context, command Command) (CommandResult, error) {
		if command.Name == "systemd-state-systemd-timesyncd.service" {
			return CommandResult{Stdout: "inactive"}, nil
		}
		return CommandResult{}, nil
	})
	if err := (Executor{Runner: runner, HostConfiguration: &host}).prepareHostSystemd(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(host.Commands) != 0 || !slices.Equal(host.inactiveNotifications, []string{"systemd-timesyncd.service"}) {
		t.Fatalf("inactive component plan = %#v", host)
	}
}

func TestExtensionConfigurationSharesUnitLifecycle(t *testing.T) {
	oldConfig, newConfig := "old", "new"
	before := manifest.NodeConfig{SystemExtensions: []manifest.SystemExtension{{
		Bundle: "registry.example/tools:v1",
		State:  manifest.SystemExtensionPresent,
		Units: []manifest.SystemExtensionUnit{{
			Name:   "tools.service",
			Enable: true,
		}},
		Configuration: manifest.SystemExtensionConfiguration{Files: []manifest.HostConfigurationFile{{
			Path:    "/etc/tools.conf",
			Content: &oldConfig,
		}}},
	}}}
	after := before
	after.SystemExtensions = slices.Clone(before.SystemExtensions)
	after.SystemExtensions[0].Configuration.Files = []manifest.HostConfigurationFile{{Path: "/etc/tools.conf", Content: &newConfig}}
	if !extensionPayloadsEqual(before.SystemExtensions, after.SystemExtensions) {
		t.Fatal("configuration change classified as payload change")
	}
	plan := planHostConfigurationChange(effectiveHostConfiguration(before), effectiveHostConfiguration(after), t.TempDir())
	if !plan.Live || plan.unitNotifications["tools.service"] != "try-reload-or-restart" {
		t.Fatalf("extension plan = %#v", plan)
	}
	after.SystemExtensions[0].Bundle = "registry.example/tools:v2"
	if extensionPayloadsEqual(before.SystemExtensions, after.SystemExtensions) {
		t.Fatal("new payload classified as configuration-only")
	}
}

func TestDependencyFailureRollsBack(t *testing.T) {
	host := planHostConfigurationChange(manifest.HostConfiguration{}, manifest.HostConfiguration{EnabledUnits: []string{"one.service", "two.service"}}, t.TempDir())
	plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
	runner := &fakeCommandRunner{results: map[string]CommandResult{
		"systemd-state-one.service":      {Stdout: "inactive"},
		"systemd-state-two.service":      {Stdout: "inactive"},
		"systemd-unit-load-one.service":  {Stdout: "loaded"},
		"systemd-unit-load-two.service":  {Stdout: "loaded"},
		"systemd-units-stop-for-restart": {Stdout: "katl-systemd-transaction-complete"},
		// A Requires dependency failed, so the transient service never ran even
		// though systemd-run exited zero.
		"systemd-units-restart": {ExitStatus: 0},
		"systemd-units-stop":    {Stdout: "katl-systemd-transaction-complete"},
	}}
	status, _, err := (Executor{Runner: runner, Activator: &fakeActivator{}, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)
	if err == nil || !strings.Contains(err.Error(), "dependency transaction did not complete") || status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionPassed {
		t.Fatalf("error=%v rollback=%#v", err, status.Rollback)
	}
}

func TestExplicitUnitActions(t *testing.T) {
	content := "[Service]\nExecStart=/usr/bin/true\n"
	for _, tc := range []struct {
		name, action, want string
		masked             bool
	}{
		{name: "force start", action: "restart", want: "restart"},
		{name: "definition overrides reload", action: "reload", want: "try-restart"},
		{name: "mask overrides notification", action: "restart", masked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desired := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
				"unit": {
					Files:  []manifest.HostConfigurationFile{{Path: "/etc/systemd/system/example.service", Content: &content}},
					Notify: manifest.HostConfigurationNotifications{Systemd: []manifest.HostConfigurationSystemdNotification{{Unit: "example.service", Action: tc.action}}},
				},
			}}
			if tc.masked {
				desired.MaskedUnits = []string{"example.service"}
			}
			plan := planHostConfigurationChange(manifest.HostConfiguration{}, desired, t.TempDir())
			if got := plan.unitNotifications["example.service"]; got != tc.want {
				t.Fatalf("notification = %q, want %q", got, tc.want)
			}
		})
	}
}

// systemdModel answers systemctl the way the manager does for units whose
// definitions the active generation supplies: daemon-reload loads exactly
// those units, and jobs for a unit that is not loaded fail with exit status 5.
type systemdModel struct {
	definitions map[string][]string
	current     string
	active      map[string]bool
	loaded      map[string]bool
	// broken fails to start while brokenIn is active.
	broken, brokenIn string
	// exits starts and then fails, as a simple service does.
	exits bool
	// failed units have also used up their start limit.
	failed   map[string]bool
	commands []string
}

func (m *systemdModel) Activate(_ context.Context, record generation.Record) error {
	m.current = record.GenerationID
	return nil
}

func (m *systemdModel) Rollback(_ context.Context, target string) error {
	m.current = target
	return nil
}

func (m *systemdModel) Run(_ context.Context, command Command) (CommandResult, error) {
	argv := command.Argv
	m.commands = append(m.commands, strings.Join(argv, " "))
	if argv[0] == "systemd-run" {
		for _, arg := range argv {
			if units, ok := strings.CutPrefix(arg, "--property=Conflicts="); ok {
				for _, unit := range strings.Fields(units) {
					m.active[unit] = false
				}
			}
			if units, ok := strings.CutPrefix(arg, "--property=Requires="); ok {
				for _, unit := range strings.Fields(units) {
					if result, ok := m.start(unit); !ok {
						return result, nil
					}
				}
			}
		}
		return CommandResult{Stdout: "katl-systemd-transaction-complete"}, nil
	}
	if argv[0] != "systemctl" {
		return CommandResult{}, nil
	}
	switch argv[1] {
	case "show":
		unit := argv[len(argv)-1]
		switch argv[2] {
		case "--property=ActiveState":
			if m.failed[unit] {
				return CommandResult{Stdout: "failed\n"}, nil
			}
			if m.active[unit] {
				return CommandResult{Stdout: "active\n"}, nil
			}
			return CommandResult{Stdout: "inactive\n"}, nil
		case "--property=LoadState":
			if m.loaded[unit] {
				return CommandResult{Stdout: "loaded\n"}, nil
			}
			return CommandResult{Stdout: "not-found\n"}, nil
		}
		return CommandResult{Stdout: "no\n"}, nil
	case "daemon-reload":
		m.loaded = map[string]bool{}
		for _, unit := range m.definitions[m.current] {
			m.loaded[unit] = true
		}
	case "reset-failed":
		for _, unit := range argv[2:] {
			delete(m.failed, unit)
		}
	case "stop":
		for _, unit := range argv[2:] {
			// Stopping a running unit after its definition left the active
			// generation would run without the ExecStop files it shipped.
			if m.active[unit] && !slices.Contains(m.definitions[m.current], unit) {
				return CommandResult{ExitStatus: 1, Stderr: "ExecStop for " + unit + " is missing."}, nil
			}
			m.active[unit] = false
		}
	case "restart", "try-restart", "start", "reload", "reload-or-restart":
		for _, unit := range argv[2:] {
			if argv[1] == "try-restart" && !m.active[unit] {
				continue
			}
			if result, ok := m.start(unit); !ok {
				return result, nil
			}
		}
	}
	return CommandResult{}, nil
}

func (m *systemdModel) start(unit string) (CommandResult, bool) {
	if !m.loaded[unit] {
		return CommandResult{ExitStatus: 5, Stderr: "Unit " + unit + " not found."}, false
	}
	if m.failed[unit] {
		return CommandResult{ExitStatus: 1, Stderr: "Job for " + unit + " failed because start of the service was attempted too often."}, false
	}
	if unit == m.broken && m.current == m.brokenIn {
		m.active[unit] = false
		m.failed = map[string]bool{unit: true}
		if m.exits {
			return CommandResult{}, true
		}
		return CommandResult{ExitStatus: 1, Stderr: "Job for " + unit + " failed."}, false
	}
	m.active[unit] = true
	return CommandResult{}, true
}

func testUnitFile(path, content string) manifest.HostConfigurationFile {
	return manifest.HostConfigurationFile{Path: path, Content: &content}
}

func TestUnitFileRemovalPlansRemove(t *testing.T) {
	current := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"app": {Files: []manifest.HostConfigurationFile{testUnitFile("/etc/systemd/system/app.service", "[Service]\nExecStart=/usr/bin/sleep infinity\n")}},
	}}

	plan := planHostConfigurationChange(current, manifest.HostConfiguration{}, t.TempDir())

	if !plan.Live {
		t.Fatalf("plan staged removal: %s", plan.Message)
	}
	var actions []string
	for _, effect := range plan.Effects {
		if effect.Target == "systemd unit app.service" {
			actions = append(actions, effect.Action)
		}
	}
	if !slices.Equal(actions, []string{"stop-and-remove"}) {
		t.Fatalf("app.service effects = %q, want only stop-and-remove", actions)
	}
}

func TestLiveUnitFileRemoval(t *testing.T) {
	plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
	previous := plan.GenerationRecord.ConfigApply.PreviousGeneration
	candidate := plan.GenerationRecord.GenerationID
	other := "/etc/systemd/system/other.service.d/env.conf"
	current := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"app":   {Files: []manifest.HostConfigurationFile{testUnitFile("/etc/systemd/system/app.service", "[Service]\nExecStart=/usr/bin/sleep infinity\n")}},
		"other": {Files: []manifest.HostConfigurationFile{testUnitFile(other, "[Service]\nEnvironment=VALUE=old\n")}},
	}}
	desired := manifest.HostConfiguration{Sets: map[string]manifest.HostConfigurationSet{
		"other": {Files: []manifest.HostConfigurationFile{testUnitFile(other, "[Service]\nEnvironment=VALUE=new\n")}},
	}}

	for _, test := range []struct {
		name string
		// vendor is a definition the removed file overrode.
		vendor, failOther, inactive bool
		wantActive                  bool
	}{
		{name: "stops and unloads"},
		{name: "runs remaining vendor definition", vendor: true, wantActive: true},
		{name: "leaves stopped vendor definition stopped", vendor: true, inactive: true},
		{name: "rolls back after a later failure", failOther: true, wantActive: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := planHostConfigurationChange(current, desired, t.TempDir())
			model := &systemdModel{
				definitions: map[string][]string{
					previous:  {"app.service", "other.service"},
					candidate: {"other.service"},
				},
				current: previous,
				active:  map[string]bool{"app.service": true, "other.service": true},
				loaded:  map[string]bool{"app.service": true, "other.service": true},
			}
			if test.vendor {
				model.definitions[candidate] = append(model.definitions[candidate], "app.service")
			}
			if test.inactive {
				model.active["app.service"] = false
			}
			if test.failOther {
				model.broken, model.brokenIn = "other.service", candidate
			}

			status, _, err := (Executor{Runner: model, Activator: model, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)

			if test.failOther {
				if err == nil || !strings.Contains(err.Error(), "other.service failed") {
					t.Fatalf("error = %v, want the later other.service failure\ncommands: %q", err, model.commands)
				}
				if status.Rollback == nil || status.Rollback.Result != generation.ConfigApplyActionPassed {
					t.Fatalf("rollback = %#v", status.Rollback)
				}
				if model.current != previous || !model.loaded["app.service"] {
					t.Fatalf("after rollback generation=%s app.service loaded=%t, want previous definition restored", model.current, model.loaded["app.service"])
				}
			} else if err != nil {
				t.Fatalf("apply: %v\ncommands: %q", err, model.commands)
			}
			if model.active["app.service"] != test.wantActive {
				t.Fatalf("app.service active=%t loaded=%t, want active=%t\ncommands: %q", model.active["app.service"], model.loaded["app.service"], test.wantActive, model.commands)
			}
			if !test.vendor && !test.failOther && model.loaded["app.service"] {
				t.Fatal("app.service is still loaded after its only definition was removed")
			}
			if !model.active["other.service"] {
				t.Fatal("other.service is not running")
			}
		})
	}
}

// An OS upgrade reports the units it enables and disables relative to what the
// booted generation activates, not to how this release reads its configuration.
func TestUpgradeUnitActions(t *testing.T) {
	const timeSync = "systemd-timesyncd.service"
	node := func(enabled, masked []string) manifest.NodeConfig {
		return manifest.NodeConfig{HostConfiguration: manifest.HostConfiguration{EnabledUnits: enabled, MaskedUnits: masked}}
	}
	for _, test := range []struct {
		name   string
		source []string
		// applied is the configuration --apply-config replaces current with.
		current manifest.NodeConfig
		applied *manifest.NodeConfig
		effects []string
		paths   []string
	}{
		{
			name:    "enabled by this release",
			effects: []string{"enable-and-start systemd unit " + timeSync},
			paths:   []string{"systemd:" + timeSync},
		},
		{name: "masked", current: node(nil, []string{timeSync})},
		{name: "already enabled", source: []string{timeSync}, current: node([]string{timeSync}, nil)},
		{name: "applied mask of a unit the node never ran", applied: new(node(nil, []string{timeSync}))},
		{
			name:    "applied removal keeps the default",
			source:  []string{"a.service"},
			current: node([]string{"a.service"}, nil),
			applied: new(node(nil, nil)),
			effects: []string{"disable-and-stop systemd unit a.service", "enable-and-start systemd unit " + timeSync},
			paths:   []string{"systemd:a.service", "systemd:" + timeSync},
		},
		{
			name:    "applied addition is reported once",
			applied: new(node([]string{"a.service"}, nil)),
			effects: []string{"enable-and-start systemd unit a.service", "enable-and-start systemd unit " + timeSync},
			paths:   []string{"systemd:a.service", "systemd:" + timeSync},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := test.current
			var actions []generation.ConfigApplyDomainAction
			if test.applied != nil {
				target = *test.applied
				plan := planHostConfigurationChange(effectiveHostConfiguration(test.current), effectiveHostConfiguration(target), t.TempDir())
				actions = domainActions(generation.ApplyModeNextBoot, []string{DomainHostConfiguration}, Change{
					Domain: DomainHostConfiguration, Paths: plan.Paths, PathKinds: plan.PathKinds, Effects: plan.Effects,
				})
			}

			var effects, paths []string
			for _, action := range UpgradeUnitActions(actions, test.source, target) {
				for _, effect := range action.Effects {
					if effect.Action == "enable-and-start" || effect.Action == "disable-and-stop" {
						effects = append(effects, effect.Action+" "+effect.Target)
					}
				}
				for _, path := range action.Paths {
					if strings.HasPrefix(path, "systemd:") {
						paths = append(paths, path)
					}
				}
			}
			slices.Sort(effects)
			slices.Sort(paths)

			if !slices.Equal(effects, test.effects) || !slices.Equal(paths, test.paths) {
				t.Fatalf("effects = %q, paths = %q, want %q and %q", effects, paths, test.effects, test.paths)
			}
		})
	}
}

func (*systemdModel) CheckConfextMerge(context.Context, string) error { return nil }

func TestFailedServiceStartIsNotKept(t *testing.T) {
	const unit = "example.service"
	config := func(value string) manifest.HostConfiguration {
		return manifest.HostConfiguration{
			EnabledUnits: []string{unit},
			Sets: map[string]manifest.HostConfigurationSet{"example": {
				Files:  []manifest.HostConfigurationFile{testUnitFile("/etc/example.conf", value)},
				Notify: manifest.HostConfigurationNotifications{Systemd: []manifest.HostConfigurationSystemdNotification{{Unit: unit, Action: "try-reload-or-restart"}}},
			}},
		}
	}
	for _, tc := range []struct {
		name          string
		exits         bool
		alreadyFailed bool
		broken        bool
	}{
		{name: "restart fails", broken: true},
		{name: "service exits after it starts", broken: true, exits: true},
		{name: "corrected configuration starts a failed service", alreadyFailed: true},
		{name: "failed service is not reported as applied", alreadyFailed: true, broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := planHostConfigurationChange(config("old"), config("new"), t.TempDir())
			plan := liveExecutorPlan(t, []Change{{Domain: DomainHostConfiguration, LivePreflightOK: true}})
			model := &systemdModel{
				definitions: map[string][]string{plan.GenerationRecord.GenerationID: {unit}},
				active:      map[string]bool{unit: !tc.alreadyFailed},
				loaded:      map[string]bool{unit: true},
				failed:      map[string]bool{unit: tc.alreadyFailed},
				exits:       tc.exits,
			}
			model.definitions[plan.GenerationRecord.ConfigApply.PreviousGeneration] = []string{unit}
			if tc.broken {
				model.broken, model.brokenIn = unit, plan.GenerationRecord.GenerationID
			}

			status, outcome, err := (Executor{Runner: model, Activator: model, HostConfiguration: &host, Now: fixedNow}).ExecuteLive(t.Context(), plan)

			if !tc.broken {
				if err != nil || !model.active[unit] {
					t.Fatalf("error = %v, active = %t, commands = %q", err, model.active[unit], model.commands)
				}
				return
			}
			if err == nil {
				t.Fatalf("apply succeeded with a failed unit; commands = %q", model.commands)
			}
			// A unit that was running before runs the previous configuration again.
			if !tc.alreadyFailed && (outcome != OutcomeRolledBack || !model.active[unit] || model.failed[unit]) {
				t.Fatalf("outcome = %v, active = %t, rollback = %#v, commands = %q", outcome, model.active[unit], status.Rollback, model.commands)
			}
		})
	}
}
