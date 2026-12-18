package thinkingproxy

import "bytes"

const (
	maxSSEEventBytes    = 8 << 20
	maxJSONObserveBytes = 64 << 20
)

type responseObserver interface {
	ObserveSSE(data []byte)
	ObserveJSON(body []byte)
	Finish()
}

type sseParser struct {
	onData    func([]byte)
	lineBuf   []byte
	eventData []byte
	oversized bool
	skipLine  bool
}

func newSSEParser(onData func([]byte)) *sseParser {
	return &sseParser{onData: onData}
}

func (p *sseParser) Feed(chunk []byte) {
	for _, b := range chunk {
		if p.skipLine {
			if b == '\n' {
				p.skipLine = false
			}
			continue
		}
		if b == '\n' {
			p.processLine(p.lineBuf)
			p.lineBuf = p.lineBuf[:0]
			continue
		}
		if len(p.lineBuf) >= maxSSEEventBytes {
			p.skipLine = true
			p.lineBuf = p.lineBuf[:0]
			p.oversized = true
			p.eventData = p.eventData[:0]
			continue
		}
		p.lineBuf = append(p.lineBuf, b)
	}
}

func (p *sseParser) Flush() {
	if len(p.lineBuf) > 0 {
		p.processLine(p.lineBuf)
		p.lineBuf = p.lineBuf[:0]
	}
	p.finishEvent()
}

func (p *sseParser) processLine(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		p.finishEvent()
		return
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := line[len("data:"):]
	if len(payload) > 0 && payload[0] == ' ' {
		payload = payload[1:]
	}
	if p.oversized {
		return
	}
	if len(p.eventData)+len(payload)+1 > maxSSEEventBytes {
		p.oversized = true
		p.eventData = p.eventData[:0]
		return
	}
	if len(p.eventData) > 0 {
		p.eventData = append(p.eventData, '\n')
	}
	p.eventData = append(p.eventData, payload...)
}

func (p *sseParser) finishEvent() {
	if !p.oversized && len(p.eventData) > 0 && p.onData != nil {
		data := append([]byte(nil), p.eventData...)
		p.onData(data)
	}
	p.eventData = p.eventData[:0]
	p.oversized = false
}
