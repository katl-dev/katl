package operatorconsole

// RenderUnlockNotice paints the screen above the state recovery key prompt. The
// output ends below a blank row, where systemd's password agent then writes its
// prompt, so it is written once and never repainted over the agent.
func RenderUnlockNotice(width, height int, color bool) []byte {
	// The display driver can take over from the firmware framebuffer after this
	// is written and narrow the screen, which cuts off what is past the new edge.
	frame := newFrame(min(width, 80), height)
	content := NewViewport(&frame, Rect{Width: frame.Width, Height: frame.Height})
	text := func(value string) {
		content.Write(value, WrapOptions{WordWrap: true})
	}

	writeHeading(&content, "KatlOS needs a recovery key")
	text("The TPM did not unlock this node's encrypted state partition. The node cannot finish booting, and is not reachable over the network, until it is unlocked.")
	content.advance(1)
	text("Print the saved keys on a workstation that has them:")
	content.advance(1)
	content.Write("katlctl node encryption recovery-key NODE --config cluster.yaml", WrapOptions{WordWrap: true, FirstIndent: 2, ContinuationIndent: 2})
	content.advance(1)
	text("Type a key below and press Enter. If it is refused, try each of the other active and pending keys.")

	output := serializeFrame(nil, &frame, content.rowsUsed(), color, true)
	// A colour frame leaves the cursor on its last row.
	if color {
		output = append(output, '\n')
	}
	return append(output, '\n')
}
