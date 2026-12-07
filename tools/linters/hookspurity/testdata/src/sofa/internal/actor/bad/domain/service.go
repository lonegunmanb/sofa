package domain

import "fmt"

// Config is pure data: it has no pointer-receiver methods, so it may hold maps.
type Config struct {
	Cache map[string]int // want `\[HP005\] mutating or holding mutable receiver field "Cache"`
}

// Service is a service because it declares a pointer-receiver method, but its
// underlying struct comes from the named type Config.
type Service Config

func (s *Service) Eval() {
	_ = s.Cache
}

// Direct groups two mutable fields on one declaration line.
type Direct struct {
	Left, Right map[string]int // want `\[HP005\] mutating or holding mutable receiver field "Left"` `\[HP005\] mutating or holding mutable receiver field "Right"`
}

func (d *Direct) Eval() {
	_ = d.Left
	_ = d.Right
}

// Paren exercises receiver-rooted writes through increment, index, dereference
// and plain assignment.
type Paren struct {
	M     map[string]int // want `\[HP005\] mutating or holding mutable receiver field "M"`
	Count int
}

func (p *Paren) Bump() {
	p.Count++              // want `\[HP005\] mutating or holding mutable receiver field "Count"`
	p.M["k"] = 1           // want `\[HP005\] mutating or holding mutable receiver field "M"`
	(*p).Count = 3         // want `\[HP005\] mutating or holding mutable receiver field "Count"`
	p.M = map[string]int{} // want `\[HP005\] mutating or holding mutable receiver field "M"`
}

// Nested hides a mutable map behind a nested value struct.
type Nested struct {
	Inner struct { // want `\[HP005\] mutating or holding mutable receiver field "Inner"`
		M map[string]int
	}
}

func (n *Nested) Eval() {
	_ = n.Inner.M
}

// Holder mixes interface, channel and func fields.
type Holder struct {
	Sink fmt.Stringer // want `\[HP005\] mutating or holding mutable receiver field "Sink"`
	Ch   chan int     // want `\[HP001\] concurrency primitive \(channel type\)` `\[HP005\] mutating or holding mutable receiver field "Ch"`
	Fn   func() int64 // want `\[HP005\] mutating or holding mutable receiver field "Fn"`
}

func (h *Holder) Eval() {
	_ = h.Sink
	_ = h.Ch
	_ = h.Fn
}

// Logic exercises receiver-rooted writes.
type Logic struct {
	maxBatch int
	cache    map[string]string // want `\[HP005\] mutating or holding mutable receiver field "cache"`
	buf      []byte            // want `\[HP005\] mutating or holding mutable receiver field "buf"`
	ptr      *int              // want `\[HP005\] mutating or holding mutable receiver field "ptr"`
	clockFn  func() int64      // want `\[HP005\] mutating or holding mutable receiver field "clockFn"`
}

func (l *Logic) Decide() {
	l.maxBatch = 2     // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	l.maxBatch++       // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	p := &l.maxBatch   // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	l.buf[0] = 0       // want `\[HP005\] mutating or holding mutable receiver field "buf"`
	(*l).maxBatch = 9  // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	l.cache["a"] = "b" // want `\[HP005\] mutating or holding mutable receiver field "cache"`
	l.ptr = nil        // want `\[HP005\] mutating or holding mutable receiver field "ptr"`
	_ = p
	_ = l.clockFn
}

// Ranged covers assignment-form range clauses, whose targets are not
// AssignStmt nodes. Declaration-form ranges stay clean.
func (l *Logic) Ranged() {
	for l.maxBatch = range []int{42} { // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	}
	for _, l.maxBatch = range []int{42} { // want `\[HP005\] mutating or holding mutable receiver field "maxBatch"`
	}
	for i, v := range []int{1} {
		_, _ = i, v
	}
}
