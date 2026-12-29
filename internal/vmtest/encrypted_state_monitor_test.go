package vmtest

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// The guest reports what tty1 shows on serial, from the kernel's own screen
// buffer, while a password is being asked. The buffer travels encoded so that
// its text cannot be mistaken for the serial prompt.
const (
	monitorReaderUnit   = "katl-vmtest-monitor.service"
	monitorReaderMarker = "katl-vmtest-monitor "
	monitorColumns      = 80
	monitorRows         = 25
)

// monitorReaderArguments are kernel arguments that add the reader to a boot.
// It shrinks tty1 to 80x25, the smallest screen a node is likely to have,
// before the prompt is drawn. The wait for udev keeps the native display driver,
// which resizes the screen as it loads, from undoing that.
func monitorReaderArguments() []string {
	credential := func(name, value string) string {
		return "systemd.set_credential_binary=" + name + ":" + base64.StdEncoding.EncodeToString([]byte(value))
	}
	unit := fmt.Sprintf(`[Unit]
DefaultDependencies=no
After=systemd-vconsole-setup.service systemd-udev-trigger.service
Before=katl-unlock-console.service
[Service]
ExecStartPre=/usr/bin/udevadm settle
ExecStartPre=/usr/bin/stty -F /dev/tty1 rows %d cols %d
ExecStart=/usr/bin/sh -c 'while sleep 2; do echo "%s$$(cat /sys/class/tty/tty0/active) $$(base64 -w0 /dev/vcs1)" >/dev/ttyS0; done'
`, monitorRows, monitorColumns, monitorReaderMarker)
	return []string{
		credential("systemd.extra-unit."+monitorReaderUnit, unit),
		credential("systemd.unit-dropin.systemd-ask-password-console.service~10-vmtest", "[Unit]\nWants="+monitorReaderUnit+"\n"),
	}
}

// monitorScreen is what the foreground virtual terminal of a guest showed.
type monitorScreen struct {
	active string
	rows   []string
}

// text is the screen with wrapped lines joined again.
func (s monitorScreen) text() string { return strings.Join(s.rows, "") }

func (s monitorScreen) String() string {
	lines := make([]string, len(s.rows))
	for i, row := range s.rows {
		lines[i] = strings.TrimRight(row, " ")
	}
	return fmt.Sprintf("foreground %s:\n%s", s.active, strings.Join(lines, "\n"))
}

// lastMonitorScreen returns the newest complete report in a serial log.
func lastMonitorScreen(serial string) (monitorScreen, bool) {
	lines := strings.Split(serial, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		_, report, ok := strings.Cut(lines[i], monitorReaderMarker)
		if !ok {
			continue
		}
		active, encoded, ok := strings.Cut(strings.TrimSpace(report), " ")
		if !ok {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(data) != monitorRows*monitorColumns {
			continue
		}
		screen := monitorScreen{active: active}
		for row := range monitorRows {
			screen.rows = append(screen.rows, string(data[row*monitorColumns:(row+1)*monitorColumns]))
		}
		return screen, true
	}
	return monitorScreen{}, false
}

// waitForMonitor waits until the foreground screen is tty1 and asks prompt for
// the attempt'th time.
func waitForMonitor(ctx context.Context, handle *VMHandle, prompt string, attempt int) (monitorScreen, error) {
	var screen monitorScreen
	_, err := AwaitState(ctx, 2*time.Minute, 500*time.Millisecond, func(context.Context) (struct{}, bool, error) {
		data, err := os.ReadFile(handle.Plan.SerialLog)
		if err != nil {
			return struct{}{}, false, err
		}
		latest, ok := lastMonitorScreen(string(data))
		if !ok {
			return struct{}{}, false, nil
		}
		screen = latest
		text := screen.text()
		if screen.active != "tty1" || strings.Count(text, prompt) != attempt {
			return struct{}{}, false, nil
		}
		// The TAB hint ends the prompt of an agent that is reading input.
		return struct{}{}, strings.Contains(text[strings.LastIndex(text, prompt):], "(press TAB for no echo)"), nil
	})
	if err != nil {
		return screen, fmt.Errorf("the monitor did not show prompt %d: %w\n%s", attempt, err, screen)
	}
	return screen, nil
}

// unlockAtMonitor reads the recovery key prompt off the monitor and types
// refused and then accepted at the keyboard.
func unlockAtMonitor(ctx context.Context, handle *VMHandle, prompt, refused, accepted string) error {
	screen, err := waitForMonitor(ctx, handle, prompt, 1)
	if err != nil {
		return err
	}
	// At 80x25 the notice and the prompt are on screen together. The sentences
	// wrap between words; the command must be whole on its row.
	words := strings.Join(strings.Fields(strings.Join(screen.rows, " ")), " ")
	for _, want := range []string{"KatlOS needs a recovery key", "each of the other active and pending keys."} {
		if !strings.Contains(words, want) {
			return fmt.Errorf("the monitor does not show %q\n%s", want, screen)
		}
	}
	const command = "  katlctl node encryption recovery-key NODE --config cluster.yaml"
	if !slices.ContainsFunc(screen.rows, func(row string) bool { return strings.TrimRight(row, " ") == command }) {
		return fmt.Errorf("the monitor does not show %q on one row\n%s", command, screen)
	}
	if err := handle.TypeKeyboard(ctx, refused+"\r"); err != nil {
		return err
	}
	screen, err = waitForMonitor(ctx, handle, prompt, 2)
	if err != nil {
		return fmt.Errorf("after a refused key: %w", err)
	}
	if strings.Contains(screen.text(), refused) {
		return fmt.Errorf("the monitor echoed a recovery key\n%s", screen)
	}
	return handle.TypeKeyboard(ctx, accepted+"\r")
}
