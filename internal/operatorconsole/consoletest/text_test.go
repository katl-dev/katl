package consoletest

import (
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/boothealth"
	installstatus "github.com/katl-dev/katl/internal/installer/status"
	"github.com/katl-dev/katl/internal/operatorconsole"
)

// A boot health alert wraps inside the Node pane while the Kubernetes pane
// fills the same rows, so a reader that only strips whitespace from the whole
// screen splices the two panes together and misses the alert.
func TestContainsReadsEachPane(t *testing.T) {
	const (
		width, height = 80, 30
		diagnostic    = "waiting for management link: systemd-networkd reports required link enp1s0 not online (carrier: no-carrier, address: off)"
	)
	snapshot := operatorconsole.Snapshot{
		Mode:       operatorconsole.ModeRuntime,
		State:      installstatus.StateWaitingForClusterBootstrap,
		Hostname:   "cp-1",
		BootHealth: boothealth.Status{State: boothealth.Pending, Diagnostic: diagnostic},
	}
	target := operatorconsole.NewRenderTarget(make([]byte, operatorconsole.RenderCapacity(width, height)), width, height)
	renderer := operatorconsole.NewRenderer(target, false)
	rendered := string(renderer.Render(&snapshot, nil))

	if !strings.Contains(rendered, divider) {
		t.Fatalf("dashboard is not split into panes:\n%s", rendered)
	}
	if strings.Contains(compact(rendered), compact(diagnostic)) {
		t.Fatalf("the alert does not interleave with the Kubernetes pane, so this case cannot reject a whole-screen reader:\n%s", rendered)
	}
	if !Contains(rendered, "Boot health pending", diagnostic, "Waiting for cluster bootstrap", "katlctl cluster bootstrap") {
		t.Errorf("Contains missed text shown in a pane:\n%s", rendered)
	}
	if Contains(rendered, diagnostic, "required link enp2s0") {
		t.Errorf("Contains matched text the dashboard does not show:\n%s", rendered)
	}
}
