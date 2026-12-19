package spec

// TrapRework describes one rework target a trap may request when its probe fails. It carries no
// JSON tags on purpose: the wire keys stay the Go field names, exactly as the frozen trap wire
// already spells them.
type TrapRework struct {
	Name          string
	On            []string
	Target        string
	TargetRaw     string
	MaxReworks    int
	MaxReworksSet bool
}

// Clone returns a copy that does not share the On slice with the receiver.
func (r TrapRework) Clone() TrapRework {
	cloned := r
	cloned.On = append([]string(nil), r.On...)
	return cloned
}
