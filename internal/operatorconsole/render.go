package operatorconsole

import (
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	minimumWidth    = 40
	minimumHeight   = 12
	maximumWidth    = 512
	maximumHeight   = 256
	wideLayoutWidth = 72
	fieldWidth      = 18
	// statusJournalRows holds the gap, heading, rule and three lines of the
	// journal below the runtime status panes.
	statusJournalRows = 7

	styleReset Style = "\x1b[0m"
	styleTitle Style = "\x1b[1;35m"
	styleGood  Style = "\x1b[1;32m"
	styleWarn  Style = "\x1b[1;33m"
	styleBad   Style = "\x1b[1;31m"
	styleDim   Style = "\x1b[90m"
)

const clearScreen = "\x1b[H\x1b[2J"

// Journal writes its newest lines into the bounded dashboard journal region.
// Implementations may retain a lock while writing.
type Journal interface {
	WriteTail(*JournalWriter)
}

// RenderCapacity returns a useful initial serialization buffer size. Layout is
// bounded by a cell Frame, so unusually long grapheme encodings may grow this
// byte buffer without escaping the fixed terminal geometry.
func RenderCapacity(width, height int) int {
	width, height = renderDimensions(width, height)
	return height * (width*utf8.UTFMax + 32)
}

// RenderTarget supplies reusable serialization storage and physical geometry.
type RenderTarget struct {
	storage []byte
	width   int
	rows    int
}

// NewRenderTarget binds storage to a terminal-sized region.
func NewRenderTarget(storage []byte, width, rows int) RenderTarget {
	return RenderTarget{storage: storage, width: width, rows: rows}
}

// Renderer paints a bounded terminal-cell frame and serializes it only after
// all content and defensive dividers have been placed.
type Renderer struct {
	frame  Frame
	output []byte
	color  bool
}

// NewRenderer binds a reusable frame and serialization buffer to a target.
func NewRenderer(target RenderTarget, color bool) Renderer {
	width, height := renderDimensions(target.width, target.rows)
	return Renderer{
		frame:  newFrame(width, height),
		output: target.storage[:0],
		color:  color,
	}
}

// MatchesDimensions reports whether the renderer owns a frame for the given
// physical terminal geometry.
func (render *Renderer) MatchesDimensions(width, height int) bool {
	width, height = renderDimensions(width, height)
	return render.frame.Width == width && render.frame.Height == height
}

// Render paints a complete dashboard. Colour output ends with a carriage
// return on the bottom row; plain snapshots retain their final newline.
func (render *Renderer) Render(snapshot *Snapshot, journal Journal) []byte {
	render.frame.reset()
	if render.frame.Width < minimumWidth || render.frame.Height < minimumHeight {
		render.paintCompact(snapshot)
	} else {
		render.paintDashboard(snapshot, journal)
	}
	render.paintFooter(snapshot)
	render.output = serializeFrame(render.output[:0], &render.frame, render.frame.Height, render.color, true)
	return render.output
}

func (render *Renderer) paintCompact(snapshot *Snapshot) {
	content := NewViewport(&render.frame, Rect{Width: render.frame.Width, Height: max(render.frame.Height-1, 0)})
	writeCompactAlerts(&content, activeAlerts(snapshot))
	presentation := presentInstaller(snapshot)
	if snapshot.Mode == ModeRuntime {
		presentation = NewDashboardModel(snapshot).Host
	}
	if content.rowsRemaining() > 0 {
		content.Write(presentation.Label, WrapOptions{Style: presentationStyle(presentation.State), WordWrap: true})
	}
	if address := snapshot.ManagementAddress; address != "" && content.rowsRemaining() > 0 {
		content.Write(address, WrapOptions{WordWrap: true})
	}
}

func (render *Renderer) paintDashboard(snapshot *Snapshot, journal Journal) {
	contentRect := Rect{Width: render.frame.Width, Height: render.frame.Height - 1}
	alerts := activeAlerts(snapshot)
	// A split runtime layout writes each alert under the pane it describes, so
	// it wraps at that pane's width. Every other layout writes the alerts as
	// full-width rows below the status.
	split := snapshot.Mode == ModeRuntime && contentRect.Width >= wideLayoutWidth
	paneWidth := (contentRect.Width - 1) / 2
	if snapshot.Mode == ModeRuntime && len(alerts) > 0 && alerts[0].fullText != "" {
		// The node's identity, addresses and journal outrank the tail of an
		// alert that can be read in full elsewhere. It gives up rows until the
		// alerts fit beside them, or fit a third of a screen too small for
		// both, but it keeps a quarter of the screen.
		statusRows, nodeRows := measureRuntimeStatusRows(contentRect, snapshot)
		width, column := contentRect.Width, alerts
		if split {
			width, column = paneWidth, paneAlerts(alerts, false)
		} else {
			nodeRows = statusRows
		}
		budget := max(contentRect.Height-nodeRows-statusJournalRows, statusRows-nodeRows+contentRect.Height/3)
		alertRows := measureAlertRows(width, column)
		rows := measureAlertRows(width, alerts[:1])
		if excess := min(alertRows-budget, rows-contentRect.Height/4); excess > 0 {
			alerts[0].maxRows = rows - excess
		}
	}
	reservedAlerts := 0
	if !split {
		reservedAlerts = min(measureAlertRows(contentRect.Width, alerts), max(contentRect.Height-1, 0))
	}
	normal := NewViewport(&render.frame, Rect{Y: contentRect.Y, Width: contentRect.Width, Height: contentRect.Height - reservedAlerts})
	if snapshot.Mode == ModeRuntime {
		render.writeRuntimeStatus(&normal, snapshot, alerts)
	} else {
		writeInstallerStatus(&normal, snapshot)
	}
	if snapshot.Mode == ModeInstaller && snapshot.State == "running" {
		value, style := "not started", Style("")
		if snapshot.DestructiveMutation {
			value, style = "started - do not power off", styleWarn
		}
		writeField(&normal, "Disk changes", value, style)
	}
	if snapshot.Handoff.URL != "" && !snapshot.InstallerStopped {
		writeField(&normal, "Configure", snapshot.Handoff.URL, "")
		writeField(&normal, "Run", "katlctl config init cluster.yaml --installer "+installerCommandEndpoint(snapshot.Handoff.URL), "")
	}

	content := NewViewport(&render.frame, contentRect)
	content.advance(normal.rowsUsed())
	if !split {
		writeAlerts(&content, alerts)
	}
	dividerStart := content.y
	if content.rowsRemaining() > 1 {
		content.advance(1)
	}
	if content.rowsRemaining() > 0 {
		headingStart := content.y
		writeHeading(&content, "Journal")
		if split && content.y-headingStart == 2 {
			dividerX := paneWidth
			// Extend through the gap and heading.
			for row := dividerStart; row < content.y-1; row++ {
				render.frame.setGlyph(dividerX, content.bounds.Y+row, "│", 1, styleDim)
			}
			render.frame.setGlyph(dividerX, content.bounds.Y+content.y-1, "┴", 1, styleDim)
		}
	}
	if content.rowsRemaining() > 0 {
		journalRows := content.rowsRemaining() - 1
		journalViewport := content.sub(Rect{Y: content.y, Width: content.bounds.Width, Height: journalRows})
		writer := newJournalWriter(journalViewport)
		if journal != nil {
			journal.WriteTail(&writer)
		}
		content.advance(journalRows)
		writeRule(&content)
	}
}

type alertSpec struct {
	label string
	value string
	style Style
	// fullText says where to read the whole value when the screen cuts it.
	fullText string
	// kubernetes places the alert under the Kubernetes pane of a split layout.
	kubernetes bool
	// maxRows limits the alert to fewer rows than its value needs.
	maxRows int
}

func activeAlerts(snapshot *Snapshot) []alertSpec {
	alerts := make([]alertSpec, 0, 7)
	if snapshot.BootHealth.Diagnostic != "" {
		fullText := "Full text: katlctl node status <node>"
		// A node away from its configured address, as on its recovery network,
		// answers only with --endpoint, and the text that says so may be cut.
		if address := snapshot.ManagementAddress; address != "" {
			fullText += "\nIf it cannot connect, add --endpoint " + address
		}
		alerts = append(alerts, alertSpec{label: "Boot health", value: snapshot.BootHealth.Diagnostic, style: styleWarn, fullText: fullText})
	}
	if strings.TrimSpace(snapshot.LastError) != "" {
		alerts = append(alerts, alertSpec{label: "Error", value: snapshot.LastError, style: styleBad})
	}
	if strings.TrimSpace(snapshot.RetryHint) != "" {
		alerts = append(alerts, alertSpec{label: "Next action", value: snapshot.RetryHint, style: styleWarn})
	}
	if strings.TrimSpace(snapshot.StatusError) != "" {
		alerts = append(alerts, alertSpec{label: "Status read", value: snapshot.StatusError, style: styleWarn})
	}
	if snapshot.StatusStale {
		alerts = append(alerts, alertSpec{label: "Status stale", value: "state has not updated recently; verify the active KatlOS operation", style: styleWarn})
	}
	if snapshot.HandoffError != "" {
		alerts = append(alerts, alertSpec{label: "Handoff read", value: snapshot.HandoffError, style: styleWarn})
	}
	if snapshot.GenerationError != "" {
		alerts = append(alerts, alertSpec{label: "Generation read", value: snapshot.GenerationError, style: styleWarn})
	} else if current := snapshot.CurrentSoftware.Generation; snapshot.BootRecoveryRequired && current != "" && snapshot.NextBootSoftware.Generation == "" {
		alerts = append(alerts, alertSpec{label: "Boot recovery", value: "No next target for current generation " + current, style: styleWarn})
	}
	if snapshot.KubernetesError != "" {
		alerts = append(alerts, alertSpec{label: "Kubernetes status", value: snapshot.KubernetesError, style: styleWarn, kubernetes: true})
	}
	return alerts
}

// paneAlerts selects the alerts written under the Kubernetes or the Node pane.
func paneAlerts(alerts []alertSpec, kubernetes bool) []alertSpec {
	var selected []alertSpec
	for _, alert := range alerts {
		if alert.kubernetes == kubernetes {
			selected = append(selected, alert)
		}
	}
	return selected
}

func measureAlertRows(width int, alerts []alertSpec) int {
	if len(alerts) == 0 {
		return 0
	}
	width, _ = renderDimensions(width, 1)
	rows := 0
	for _, alert := range alerts {
		frame := Frame{Width: width, Height: maximumHeight}
		viewport := NewViewport(&frame, Rect{Width: width, Height: maximumHeight})
		writeField(&viewport, alert.label, alert.value, alert.style)
		if alert.maxRows > 0 {
			rows += min(viewport.rowsUsed(), alert.maxRows)
		} else {
			rows += viewport.rowsUsed()
		}
	}
	return rows
}

// measureRuntimeStatusRows returns the rows the status panes use and the rows
// the Node pane uses by itself.
func measureRuntimeStatusRows(bounds Rect, snapshot *Snapshot) (total, node int) {
	scratch := Renderer{frame: newFrame(bounds.Width, bounds.Height)}
	viewport := NewViewport(&scratch.frame, Rect{Width: bounds.Width, Height: bounds.Height})
	node = scratch.writeRuntimeStatus(&viewport, snapshot, nil)
	return viewport.rowsUsed(), node
}

func writeAlerts(viewport *Viewport, alerts []alertSpec) {
	for index, alert := range alerts {
		if viewport.rowsRemaining() == 0 {
			return
		}
		remainingAlerts := len(alerts) - index - 1
		frame := Frame{Width: viewport.bounds.Width, Height: maximumHeight}
		measure := NewViewport(&frame, Rect{Width: viewport.bounds.Width, Height: maximumHeight})
		writeField(&measure, alert.label, alert.value, alert.style)
		height := min(max(measure.rowsUsed(), 1), max(viewport.rowsRemaining()-remainingAlerts, 1))
		if alert.maxRows > 0 {
			height = min(height, alert.maxRows)
		}
		pointerRows := 0
		if alert.fullText != "" && height < measure.rowsUsed() {
			pointer := NewViewport(&frame, Rect{Width: viewport.bounds.Width, Height: maximumHeight})
			rows := pointer.Write(alert.fullText, WrapOptions{WordWrap: true}).Rows
			if rows < height {
				pointerRows = rows
			}
		}
		alertViewport := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: height - pointerRows})
		writeFieldWrapped(&alertViewport, alert.label, alert.value, alert.style, pointerRows > 0)
		viewport.advance(max(alertViewport.rowsUsed(), 1))
		if pointerRows > 0 {
			viewport.Write(alert.fullText, WrapOptions{Style: alert.style, WordWrap: true})
		}
	}
}

func writeCompactAlerts(viewport *Viewport, alerts []alertSpec) {
	for index, alert := range alerts {
		if viewport.rowsRemaining() == 0 {
			return
		}
		remainingAlerts := len(alerts) - index - 1
		frame := Frame{Width: viewport.bounds.Width, Height: maximumHeight}
		measure := NewViewport(&frame, Rect{Width: viewport.bounds.Width, Height: maximumHeight})
		measure.Write(alert.label+": "+alert.value, WrapOptions{Style: alert.style, WordWrap: true})
		height := min(max(measure.rowsUsed(), 1), max(viewport.rowsRemaining()-remainingAlerts, 1))
		alertViewport := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: height})
		result := alertViewport.Write(alert.label+": "+alert.value, WrapOptions{Style: alert.style, WordWrap: true})
		viewport.advance(max(result.Rows, 1))
	}
}

// paintFooter offers a console shell only on installer media, the one image
// that starts a getty on tty2.
func (render *Renderer) paintFooter(snapshot *Snapshot) {
	var parts []string
	narrow := render.frame.Width < minimumWidth || render.frame.Height < minimumHeight
	if snapshot.Mode == ModeInstaller {
		if narrow {
			parts = append(parts, "F2: console")
		} else {
			parts = append(parts, "Ctrl+Alt+F2: console")
		}
	}
	switch {
	case narrow:
	case snapshot.SSHEnabled:
		ssh := "SSH enabled"
		if address := snapshot.ManagementAddress; address != "" {
			full := "SSH: root@" + address
			if displayWidth(strings.Join(append(slices.Clone(parts), full), " | ")) <= render.frame.Width {
				ssh = full
			}
		}
		parts = append(parts, ssh)
	case snapshot.Mode == ModeInstaller:
		parts = append(parts, "SSH disabled")
	}
	footerText := strings.Join(parts, " | ")
	footer := NewViewport(&render.frame, Rect{Y: render.frame.Height - 1, Width: render.frame.Width, Height: 1})
	footer.Write(footerText, WrapOptions{Style: styleDim})
}

type paneField struct {
	label string
	value string
	style Style
}

// writeRuntimeStatus writes the Node and Kubernetes panes. A split layout also
// writes the alerts under their panes; a stacked layout leaves them to the
// caller. It returns the rows the Node pane uses before its alerts.
func (render *Renderer) writeRuntimeStatus(content *Viewport, snapshot *Snapshot, alerts []alertSpec) int {
	model := NewDashboardModel(snapshot)
	var hostStorage [3 + maxDisplayInterfaces + 1]paneField
	host := hostStorage[:0]
	host = append(
		host,
		paneField{label: "State", value: model.Host.Label, style: presentationStyle(model.Host.State)},
		paneField{label: "Node", value: fallback(snapshot.Hostname, "Unknown")},
		paneField{label: "KatlOS", value: fallback(snapshot.CurrentSoftware.KatlOSVersion, "Unknown")},
	)
	host = appendNetworkPaneFields(host, snapshot.DisplayInterfaces, snapshot.AdditionalInterfaces)
	kubernetesTitle := "Kubernetes"
	if snapshot.Cluster.Known {
		kubernetesTitle += " · " + strconv.Itoa(snapshot.Cluster.Ready) + "/" + strconv.Itoa(snapshot.Cluster.Nodes) + " nodes ready"
	}
	kubelet := fallback(snapshot.Cluster.KubeletVersion, snapshot.LiveSoftware.KubernetesVersion)
	if snapshot.KubernetesConfigured {
		state := "Unknown"
		if snapshot.Cluster.KubeletVersion != "" {
			state = "Node not ready"
			if snapshot.Cluster.KubeletReady {
				state = "Healthy"
			}
		}
		kubelet = fallback(kubelet, "Unknown version") + " (" + state + ")"
	} else {
		kubelet = fallback(kubelet, "Not installed")
	}
	var kubernetesStorage [2 + 1 + controlPlanePodCount]paneField
	kubernetes := append(
		kubernetesStorage[:0],
		paneField{label: "State", value: model.Kubernetes.Label, style: presentationStyle(model.Kubernetes.State)},
		paneField{label: "Kubelet", value: kubelet},
	)
	if model.Kubernetes.NextAction != "" {
		kubernetes = append(
			kubernetes,
			paneField{label: "Next action", value: model.Kubernetes.NextAction},
		)
	}
	if snapshot.ControlPlane {
		kubernetes = append(kubernetes, paneField{label: "Control plane", value: fallback(snapshot.ControlPlaneEndpoint, "Local")})
		for _, pod := range snapshot.ControlPlanePods {
			value := fallback(pod.State, KubernetesPodUnknown)
			if pod.Version != "" {
				value = pod.Version + " (" + value + ")"
			}
			kubernetes = append(kubernetes, paneField{label: controlPlanePodLabel(pod.Name), value: value, style: kubernetesPodStyle(pod.State)})
		}
	}
	if content.bounds.Width < wideLayoutWidth {
		writePane(content, "Node", host)
		nodeRows := content.rowsUsed()
		writePane(content, kubernetesTitle, kubernetes)
		return nodeRows
	}

	start := content.y
	dividerX := (content.bounds.Width - 1) / 2
	paneHeight := content.rowsRemaining()
	left := content.sub(Rect{Y: start, Width: dividerX, Height: paneHeight})
	right := content.sub(Rect{X: dividerX + 1, Y: start, Width: content.bounds.Width - dividerX - 1, Height: paneHeight})
	writePane(&left, "Node", host)
	writePane(&right, kubernetesTitle, kubernetes)
	nodeRows := left.rowsUsed()
	writeAlerts(&left, paneAlerts(alerts, false))
	writeAlerts(&right, paneAlerts(alerts, true))
	used := max(left.rowsUsed(), right.rowsUsed())
	content.advance(used)
	// Decorations are painted after pane content. Even malformed input cannot
	// move them because each pane was clipped to its own viewport.
	// Vertical rules start at the parent underline, leaving its title row open.
	for offset := 1; offset < used; offset++ {
		glyph := "│"
		if offset == 1 {
			glyph = "┬"
		}
		render.frame.setGlyph(content.bounds.X+dividerX, content.bounds.Y+start+offset, glyph, 1, styleDim)
	}
	return nodeRows
}

func appendNetworkPaneFields(fields []paneField, network []NetworkInterface, additional int) []paneField {
	if len(network) == 0 {
		return append(fields, paneField{label: "Network", value: "Waiting for an active interface"})
	}
	for index, iface := range network {
		label := ""
		if index == 0 {
			label = "Network"
		}
		value := iface.Name + ": configuring"
		if len(iface.Addresses) > 0 {
			value = iface.Name + ": " + strings.Join(iface.Addresses, ", ")
		}
		if iface.AdditionalAddresses > 0 {
			value += "  + " + pluralCount(iface.AdditionalAddresses, "address", "addresses")
		}
		if iface.VRF != "" {
			value += " (VRF: " + iface.VRF + ")"
		}
		fields = append(fields, paneField{label: label, value: value})
	}
	if additional > 0 {
		fields = append(fields, paneField{value: "+ " + pluralCount(additional, "interface", "interfaces"), style: styleDim})
	}
	return fields
}

func controlPlanePodLabel(name string) string {
	switch name {
	case "kube-apiserver":
		return "API server"
	case "kube-controller-manager":
		return "Controller"
	case "kube-scheduler":
		return "Scheduler"
	case "etcd":
		return "etcd"
	default:
		return fallback(name, "Pod")
	}
}

func kubernetesPodStyle(state string) Style {
	switch state {
	case KubernetesPodRunning, KubernetesPodHealthy:
		return styleGood
	case KubernetesPodNotRunning:
		return styleBad
	case KubernetesPodStarting, KubernetesPodNotStarted:
		return styleWarn
	default:
		return styleDim
	}
}

func writePane(viewport *Viewport, title string, fields []paneField) {
	writeHeading(viewport, title)
	for _, field := range fields {
		writeField(viewport, field.label, field.value, field.style)
	}
}

func writeInstallerStatus(content *Viewport, snapshot *Snapshot) {
	presentation := presentInstaller(snapshot)
	writeField(content, "State", presentation.Label, presentationStyle(presentation.State))
	if snapshot.Hostname != "" {
		writeField(content, "Node", snapshot.Hostname, "")
	}
	writeNetwork(content, snapshot.DisplayInterfaces, snapshot.AdditionalInterfaces)
	if snapshot.Version != "" {
		writeField(content, "Media", snapshot.Version, "")
	}
	if snapshot.State == "running" && snapshot.CurrentStep != "" {
		writeField(content, "Progress", fallback(snapshot.InstallProgress, snapshot.CurrentStep), "")
	}
	waiting := snapshot.State == "starting-installer" || snapshot.State == "waiting-for-config"
	if snapshot.InstallerStatus != "" && (snapshot.State == StatePreparingInstall || waiting && snapshot.Handoff.URL == "") {
		writeField(content, "Progress", snapshot.InstallerStatus, "")
	}
	if snapshot.Generation != "" {
		value := snapshot.Generation
		if health := healthLabel(snapshot.GenerationHealth); health != "" {
			value += "  health=" + health
		}
		writeField(content, "Generation", value, healthStyle(healthLabel(snapshot.GenerationHealth)))
	}
}

func writeNetwork(content *Viewport, network []NetworkInterface, additional int) {
	for _, field := range appendNetworkPaneFields(nil, network, additional) {
		writeField(content, field.label, field.value, field.style)
	}
}

func pluralCount(count int, singular, plural string) string {
	label := plural
	if count == 1 {
		label = singular
	}
	return strconv.Itoa(count) + " " + label
}

func writeHeading(viewport *Viewport, value string) {
	if viewport.rowsRemaining() == 0 {
		viewport.markTruncated(styleTitle)
		return
	}
	heading := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: 1})
	heading.Write(value, WrapOptions{Style: styleTitle})
	viewport.advance(1)
	writeRule(viewport)
}

func writeRule(viewport *Viewport) {
	if viewport.rowsRemaining() > 0 {
		rule := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: 1})
		rule.Write(strings.Repeat("─", rule.bounds.Width), WrapOptions{Style: styleDim})
		viewport.advance(1)
	}
}

func writeField(viewport *Viewport, label, value string, style Style) {
	writeFieldWrapped(viewport, label, value, style, false)
}

func writeFieldWrapped(viewport *Viewport, label, value string, style Style, fullWidthContinuation bool) {
	if viewport.rowsRemaining() == 0 {
		viewport.markTruncated(style)
		return
	}
	if viewport.bounds.Width < 28 {
		if label != "" {
			labelView := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: 1})
			labelView.Write(label, WrapOptions{Style: styleDim})
			viewport.advance(1)
		}
		if viewport.rowsRemaining() == 0 {
			return
		}
		valueView := viewport.sub(Rect{X: 2, Y: viewport.y, Width: max(viewport.bounds.Width-2, 0), Height: viewport.rowsRemaining()})
		result := valueView.Write(value, WrapOptions{Style: style, WordWrap: true})
		viewport.advance(max(result.Rows, 1))
		return
	}

	labelWidth := min(fieldWidth, max(viewport.bounds.Width-1, 0))
	if label != "" {
		labelView := viewport.sub(Rect{Y: viewport.y, Width: labelWidth, Height: 1})
		labelView.Write(label+":", WrapOptions{})
	}
	indent := labelWidth
	if fullWidthContinuation {
		indent = 0
	}
	valueView := viewport.sub(Rect{Y: viewport.y, Width: viewport.bounds.Width, Height: viewport.rowsRemaining()})
	result := valueView.Write(value, WrapOptions{Style: style, WordWrap: true, FirstIndent: labelWidth, ContinuationIndent: indent})
	viewport.advance(max(result.Rows, 1))
}

// JournalWriter renders logical journal entries through the same bounded
// viewport and grapheme wrapper used by every dashboard field and pane.
type JournalWriter struct {
	frame      *Frame
	viewport   Viewport
	output     []byte
	standalone bool
}

// NewJournalWriter binds a journal writer to a standalone render target.
func NewJournalWriter(target RenderTarget) JournalWriter {
	width, rows := renderDimensions(target.width, target.rows)
	frame := newFrame(width, rows)
	return JournalWriter{
		frame:      &frame,
		viewport:   NewViewport(&frame, Rect{Width: width, Height: rows}),
		output:     target.storage[:0],
		standalone: true,
	}
}

func newJournalWriter(viewport Viewport) JournalWriter {
	return JournalWriter{frame: viewport.frame, viewport: viewport}
}

// Bytes returns standalone journal output.
func (writer *JournalWriter) Bytes() []byte {
	if !writer.standalone {
		return nil
	}
	writer.output = serializeFrame(writer.output[:0], writer.frame, writer.RowsWritten(), false, false)
	return writer.output
}

// RowsWritten reports the number of physical rows consumed.
func (writer *JournalWriter) RowsWritten() int {
	return writer.viewport.rowsUsed()
}

// RowsRemaining reports how many physical rows remain.
func (writer *JournalWriter) RowsRemaining() int {
	return writer.viewport.rowsRemaining()
}

// LineRows measures a journal entry through the shared hard-wrap engine.
func (writer *JournalWriter) LineRows(value []byte) int {
	frame := Frame{Width: writer.viewport.bounds.Width, Height: maximumHeight}
	measure := NewViewport(&frame, Rect{Width: frame.Width, Height: frame.Height})
	return measure.Write(string(value), WrapOptions{}).Rows
}

// WriteLine sanitizes and hard-wraps one logical journal line.
func (writer *JournalWriter) WriteLine(value []byte) bool {
	if writer.RowsRemaining() == 0 {
		return false
	}
	return writer.viewport.Write(string(value), WrapOptions{}).Rows > 0
}

func serializeFrame(output []byte, frame *Frame, rows int, color, clear bool) []byte {
	rows = min(max(rows, 0), frame.Height)
	if color && clear {
		output = append(output, clearScreen...)
	}
	for row := range rows {
		last := -1
		for column := frame.Width - 1; column >= 0; column-- {
			cell := frame.Cells[row*frame.Width+column]
			if cell.Glyph != "" || cell.continuation {
				last = column
				break
			}
		}
		activeStyle := Style("")
		for column := 0; column <= last; column++ {
			cell := frame.Cells[row*frame.Width+column]
			if cell.continuation {
				continue
			}
			if cell.Glyph == "" {
				if activeStyle != "" && color {
					output = append(output, string(styleReset)...)
					activeStyle = ""
				}
				output = append(output, ' ')
				continue
			}
			if color && cell.Style != activeStyle {
				if activeStyle != "" {
					output = append(output, string(styleReset)...)
				}
				if cell.Style != "" {
					output = append(output, string(cell.Style)...)
				}
				activeStyle = cell.Style
			}
			output = append(output, cell.Glyph...)
		}
		if activeStyle != "" && color {
			output = append(output, string(styleReset)...)
		}
		if color {
			output = append(output, '\r')
			if row < rows-1 {
				output = append(output, '\n')
			}
		} else {
			output = append(output, '\n')
		}
	}
	return output
}

func visibleWidth(value string) int {
	return displayWidth(value)
}

func installerCommandEndpoint(value string) string {
	baseURL := installerBaseURL(value)
	parsed, err := url.Parse(baseURL)
	if err == nil && parsed.Scheme == "http" && parsed.Port() == "8080" && parsed.User == nil && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == "" {
		if address := net.ParseIP(parsed.Hostname()); address != nil && address.To4() != nil {
			return address.String()
		}
	}
	return baseURL
}

func installerBaseURL(value string) string {
	value = strings.TrimSpace(value)
	if index := strings.Index(value, "/v1/"); index >= 0 {
		return value[:index]
	}
	return strings.TrimRight(value, "/")
}

func fallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func renderDimensions(width, height int) (int, int) {
	return min(max(width, 1), maximumWidth), min(max(height, 1), maximumHeight)
}
