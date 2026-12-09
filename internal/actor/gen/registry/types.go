package registry

// LivenessSweepRequest is the durable reminder payload. The sweep is addressed by
// the drain generation it was scheduled for, so a stale reminder can never close
// a reservation it does not own.
type LivenessSweepRequest struct {
	Epoch uint64 `json:"epoch,omitempty"`
}

// LivenessSweepAck reports whether the sweep closed an expired reservation.
type LivenessSweepAck struct {
	Swept bool `json:"swept"`
}
