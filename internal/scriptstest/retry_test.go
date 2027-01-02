package scriptstest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// scripts/retry is the shell retry owner. Wrong implementations this
// separates: retrying without a per-attempt limit, waiting on an attempt that
// ignores SIGTERM, making more or fewer attempts than asked, retrying
// silently, giving up without saying why, and passing a malformed override
// through to arithmetic or to the command, reporting it as a failed attempt,
// removing a watched file between attempts, never stalling an attempt that
// adds nothing to the file an earlier one left, and judging the growth of a
// file that started over against its largest size.
func TestRetry(t *testing.T) {
	script := filepath.Join(repoRoot(t), "scripts", "retry")

	// The command fails, stalls or succeeds per attempt as its plan lists; a
	// "deaf" attempt stalls ignoring SIGTERM.
	run := func(t *testing.T, plan []string, args ...string) (int, string, int) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "plan"), []byte(strings.Join(plan, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		command := writeFakeExecutable(t, dir, "attempt", `echo >> "$1/calls"
case "$(sed -n "$(wc -l < "$1/calls")p" "$1/plan")" in
    ok) exit 0 ;;
    stall) exec sleep 60 ;;
    deaf) trap '' TERM; sleep 60 ;;
    *) exit 3 ;;
esac
`)
		cmd := exec.Command(script, slices.Concat(args, []string{"--title", "Fetch retry", "--what", "fetch thing", "--", command, dir})...)
		cmd.Env = append(os.Environ(), "GITHUB_ACTIONS=true")
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := cmd.Run()
		exit := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exit = exitErr.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		calls := 0
		if data, err := os.ReadFile(filepath.Join(dir, "calls")); err == nil {
			calls = strings.Count(string(data), "\n")
		}
		return exit, stderr.String(), calls
	}
	limits := []string{"--attempts", "3", "--backoff", "0", "--timeout", "1", "--kill-after", "1"}

	t.Run("retries until an attempt succeeds", func(t *testing.T) {
		exit, stderr, calls := run(t, []string{"fail", "ok"}, limits...)
		if exit != 0 || calls != 2 {
			t.Fatalf("exit %d after %d attempts:\n%s", exit, calls, stderr)
		}
		if !strings.Contains(stderr, "::warning title=Fetch retry::fetch thing: attempt 1/3 exited 3") {
			t.Errorf("retry has no warning annotation:\n%s", stderr)
		}
	})

	t.Run("bounds each attempt", func(t *testing.T) {
		for _, stall := range []string{"stall", "deaf"} {
			started := time.Now()
			exit, stderr, calls := run(t, []string{stall, "ok"}, limits...)
			if exit != 0 || calls != 2 {
				t.Fatalf("%s: exit %d after %d attempts:\n%s", stall, exit, calls, stderr)
			}
			if elapsed := time.Since(started); elapsed > 20*time.Second {
				t.Errorf("%s: a 1-second attempt limit took %s", stall, elapsed)
			}
			if !strings.Contains(stderr, "timed out after 1s") {
				t.Errorf("%s: attempt not reported as a timeout:\n%s", stall, stderr)
			}
		}
	})

	t.Run("gives up after its attempts", func(t *testing.T) {
		exit, stderr, calls := run(t, []string{"fail", "fail", "fail", "ok"}, append(limits, "--hint", "check the mirror")...)
		if exit != 1 || calls != 3 {
			t.Fatalf("exit %d after %d attempts, want exit 1 after 3:\n%s", exit, calls, stderr)
		}
		if strings.Count(stderr, "::warning") != 2 {
			t.Errorf("want a retry annotation before each of the two retries:\n%s", stderr)
		}
		if !strings.Contains(stderr, "::error title=Fetch retry::fetch thing: attempt 3/3 exited 3 after ") || !strings.Contains(stderr, "; giving up; check the mirror\n") {
			t.Errorf("final failure has no error annotation with its reason and hint:\n%s", stderr)
		}
	})

	// A watched file carries an attempt's progress to the next one.
	watched := func(t *testing.T, body string, args ...string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		command := writeFakeExecutable(t, dir, "attempt", `echo >> "$1/calls"
call=$(wc -l < "$1/calls")
file=$1/file
`+body)
		options := slices.Concat(limits[:4], args, []string{"--stall-file", filepath.Join(dir, "file"), "--title", "Fetch retry", "--what", "fetch thing", "--", command, dir})
		output, err := exec.Command(script, options...).CombinedOutput()
		return string(output), err
	}

	t.Run("leaves the watched file to the next attempt", func(t *testing.T) {
		output, err := watched(t, `if ((call == 1)); then
    printf ab > "$file"
    exit 1
fi
[[ "$(cat "$file")" == ab ]] || exit 4
printf cd >> "$file"
mv "$file" "$file.complete"
`, "--timeout", "10", "--stall-timeout", "5")
		if err != nil {
			t.Fatalf("the second attempt did not find the first one's bytes: %v\n%s", err, output)
		}
	})

	// The second attempt empties the file once the monitor has seen it and
	// then grows it slowly, for longer than the stall window and without ever
	// reaching its earlier size.
	t.Run("counts growth after the file starts over", func(t *testing.T) {
		output, err := watched(t, `if ((call == 1)); then
    printf '%0100d' 0 > "$file"
    exit 1
fi
sleep 1.2
: > "$file"
for ((i = 0; i < 14; i++)); do
    printf x >> "$file"
    sleep 0.4
done
mv "$file" "$file.complete"
`, "--attempts", "2", "--timeout", "30", "--stall-timeout", "3")
		if err != nil {
			t.Fatalf("a progressing attempt was aborted: %v\n%s", err, output)
		}
	})

	// Bytes already there do not keep a resumed attempt alive.
	t.Run("aborts an attempt that adds nothing to the file", func(t *testing.T) {
		output, err := watched(t, `if ((call == 1)); then
    printf ab > "$file"
    exit 1
fi
exec sleep 60
`, "--attempts", "2", "--timeout", "30", "--stall-timeout", "2")
		if err == nil || !strings.Contains(output, "attempt 2/2 stalled for 2s") {
			t.Fatalf("expected the idle attempt to stall: %v\n%s", err, output)
		}
	})

	// The deadline leaves too little time for the missing bytes at this rate.
	// The last attempt has nowhere to go, so the same rate does not end it.
	t.Run("ends a too slow attempt while another remains", func(t *testing.T) {
		deadline := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
		output, err := watched(t, `for ((i = 0; i < 10; i++)); do
    printf x >> "$file"
    sleep 0.4
done
mv "$file" "$file.complete"
`, "--attempts", "2", "--timeout", "30", "--deadline", deadline, "--stall-timeout", "2", "--stall-size", "100000")
		if err != nil || !strings.Contains(output, "attempt 1/2 received ") || !strings.Contains(output, "bytes in 2s, too slow for the ") {
			t.Fatalf("expected the first attempt alone to be ended as too slow: %v\n%s", err, output)
		}
	})

	// Every other window is slower than the average the deadline needs, yet the
	// whole transfer makes it, so no attempt may be ended. The clock sets what
	// has arrived, so a loaded host does not slow the transfer down.
	t.Run("leaves an uneven transfer that will make the deadline", func(t *testing.T) {
		deadline := strconv.FormatInt(time.Now().Add(24*time.Second).Unix(), 10)
		output, err := watched(t, `start=${EPOCHREALTIME//[!0-9]/} sent=0
while ((sent < 1100)); do
    elapsed=$(((${EPOCHREALTIME//[!0-9]/} - start) / 1000))
    # 45 bytes a second for four seconds, then 75 for four.
    part=$((elapsed % 8000))
    due=$((elapsed / 8000 * 480 + (part < 4000 ? part * 45 / 1000 : 180 + (part - 4000) * 75 / 1000)))
    ((due <= 1100)) || due=1100
    if ((due > sent)); then
        printf '%0*d' "$((due - sent))" 0 >> "$file"
        sent=$due
    fi
    sleep 0.2
done
mv "$file" "$file.complete"
`, "--attempts", "2", "--timeout", "30", "--deadline", deadline, "--stall-timeout", "4", "--stall-size", "1100")
		if err != nil || strings.Contains(output, "attempt 2/2") {
			t.Fatalf("a sufficient transfer was ended: %v\n%s", err, output)
		}
	})

	t.Run("rejects malformed limits", func(t *testing.T) {
		for _, bad := range [][]string{
			{"--attempts", "0", "--backoff", "0", "--timeout", "1"},
			{"--attempts", "three", "--backoff", "0", "--timeout", "1"},
			{"--attempts", "2", "--backoff", "-1", "--timeout", "1"},
			{"--attempts", "2", "--backoff", "0", "--timeout", "0"},
			{"--attempts", "2", "--backoff", "0", "--timeout", ""},
			{"--attempts", "2", "--backoff", "0", "--timeout", "1", "--kill-after", "0"},
			{"--attempts", "2", "--backoff", "0", "--timeout", "1", "--stall-timeout", "1", "--stall-file", "unused", "--deadline", "1", "--stall-size", "-1"},
		} {
			exit, stderr, calls := run(t, []string{"ok"}, bad...)
			if exit != 2 || calls != 0 {
				t.Errorf("%v: exit %d after %d attempts, want exit 2 before any:\n%s", bad, exit, calls, stderr)
			}
			if !strings.Contains(stderr, "::error title=Fetch retry::fetch thing: usage error: ") || strings.Contains(stderr, "giving up") {
				t.Errorf("%v: not reported as a usage error:\n%s", bad, stderr)
			}
		}
	})
}
