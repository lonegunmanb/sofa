package session

func testReadOnlyPolicy(roles ...string) SessionPolicy {
	return SessionPolicy{ReadOnlyRoles: append([]string(nil), roles...)}
}

func testLockedPhasePolicy(denialReason string, allowedHostTools ...string) SessionPolicy {
	return SessionPolicy{LockedPhase: &LockedPhasePolicy{
		AllowedHostTools:     append([]string(nil), allowedHostTools...),
		ToolLockDenialReason: denialReason,
	}}
}
