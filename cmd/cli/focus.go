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
		if b == 0x1b {
			p.state = focusStateESC
			continue
		}
		switch p.state {
		case focusStateESC:
			if b == '[' {
				p.state = focusStateCSI
			} else {
				p.state = focusStateGround
			}
		case focusStateCSI:
			switch b {
			case 'I':
				p.focused = true
			case 'O':
				p.focused = false
			}
			p.state = focusStateGround
		}
	}
}
