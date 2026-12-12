package mcpserver

import "time"

// ReapIdleSessionsNow drives exactly one idle-session reaper pass at the supplied instant. The
// external lifecycle tests use it to prove registry eviction deterministically instead of sleeping
// through a real idle window, which is fragile under CPU contention.
func (h *Handler) ReapIdleSessionsNow(now time.Time) {
	h.reapIdleSessionsOnce(now)
}
