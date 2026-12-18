package thinkingproxy

import (
	"bytes"
)

const maxSSEEventBytes = 8 << 20

type sseParser struct {
	onEvent   func(event string, data []byte)
	line      []byte
	lineLen   int
	eventName string
	data      []byte
	discard   bool
	skipLF    bool
}

func (p *sseParser) feed(chunk []byte) {
	for _, b := range chunk {
		if p.skipLF {
			p.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if b == '\n' || b == '\r' {
			p.finishLine()
			p.skipLF = b == '\r'
			continue
		}
		p.appendByte(b)
	}
}

func (p *sseParser) finish() {
	// SSE dispatches only on a blank-line event terminator. EOF and an
	// unterminated final event are discarded rather than committed.
	p.resetEvent()
}

func (p *sseParser) appendByte(b byte) {
	p.lineLen++
	if p.discard {
		return
	}
	if p.lineLen > maxSSEEventBytes || len(p.line) >= maxSSEEventBytes {
		p.discard = true
		p.line = p.line[:0]
		p.data = p.data[:0]
		return
	}
	p.line = append(p.line, b)
}

func (p *sseParser) finishLine() {
	if p.lineLen == 0 {
		if !p.discard && len(p.data) > 0 {
			p.dispatch()
		}
		p.resetEvent()
		return
	}
	if !p.discard {
		p.parseLine(p.line)
	}
	p.line = p.line[:0]
	p.lineLen = 0
}

func (p *sseParser) parseLine(line []byte) {
	if len(line) == 0 || line[0] == ':' {
		return
	}
	field, value := splitSSEField(line)
	switch field {
	case "event":
		if len(value) > maxSSEEventBytes {
			p.discard = true
			p.data = p.data[:0]
			return
		}
		p.eventName = string(value)
	case "data":
		p.appendData(value)
	}
}

func (p *sseParser) appendData(value []byte) {
	extra := len(value)
	if len(p.data) > 0 {
		extra++
	}
	if len(p.data)+extra > maxSSEEventBytes {
		p.discard = true
		p.data = p.data[:0]
		return
	}
	if len(p.data) > 0 {
		p.data = append(p.data, '\n')
	}
	p.data = append(p.data, value...)
}

func (p *sseParser) dispatch() {
	if p.onEvent != nil {
		p.onEvent(p.eventName, p.data)
	}
}

func (p *sseParser) resetEvent() {
	p.line = p.line[:0]
	p.lineLen = 0
	p.eventName = ""
	p.data = p.data[:0]
	p.discard = false
}

func splitSSEField(line []byte) (string, []byte) {
	index := bytes.IndexByte(line, ':')
	if index < 0 {
		return string(line), nil
	}
	field := string(line[:index])
	value := line[index+1:]
	if len(value) > 0 && value[0] == ' ' {
		value = value[1:]
	}
	return field, value
}
