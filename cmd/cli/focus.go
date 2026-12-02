package main

type focusParseState int

const (
	focusStateGround focusParseState = iota
	focusStateESC
	focusStateCSI
)

// focusParser scans terminal input bytes for xterm DECSET 1004 focus events:
//   - ESC [ I ([I): terminal gained focus
//   - ESC [ O ([O): terminal lost focus
//
// Initial state assumes focused=true because the user just submitted a prompt.
type focusParser struct {
	state   focusParseState
	focused bool
}

func newFocusParser() focusParser {
	return focusParser{focused: true}
}

func (p *focusParser) feed(data []byte) {
	for _, b := range data {
		switch p.state {
		case focusStateGround:
			if b == 0x1b {
				p.state = focusStateESC
			}
		case focusStateESC:
			switch b {
			case '[':
				p.state = focusStateCSI
			case 0x1b:
				p.state = focusStateESC
			default:
				p.state = focusStateGround
			}
		case focusStateCSI:
			switch b {
			case 'I':
				p.focused = true
				p.state = focusStateGround
			case 'O':
				p.focused = false
				p.state = focusStateGround
			case 0x1b:
				p.state = focusStateESC
			default:
				p.state = focusStateGround
			}
		}
	}
}
