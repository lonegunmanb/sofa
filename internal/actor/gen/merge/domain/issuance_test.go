package domain

import (
	"testing"

	mergetypes "github.com/lonegunmanb/sofa/internal/actor/merge"
)

// TestTicketIssuanceBindsKeyAndFirstIssuedAt locks the modeled identity of one
// acquisition: retries of the same key preserve the first IssuedAt verbatim,
// while a launch rejection allocates a new key, sequence and issuance.
func TestTicketIssuanceBindsKeyAndFirstIssuedAt(t *testing.T) {
	state := NewState()
	state, admitted := state.Admit("t1", mergetypes.CandidateTicket{RequestID: "t1"}, "merge/a/t1/a0", false)
	if !admitted {
		t.Fatal("ticket was not admitted")
	}

	state, changed := state.BeginClaim("t1", "", 100)
	if !changed {
		t.Fatal("first BeginClaim must persist the issuance")
	}
	ticket, ok := state.Ticket("t1")
	if !ok {
		t.Fatal("ticket missing after BeginClaim")
	}
	issuance, ok := ticket.Issuance()
	if !ok || issuance.Key != "merge/a/t1/a0" || issuance.IssuedAt != 100 || issuance.Seq != 0 {
		t.Fatalf("first issuance = %+v, ok=%v", issuance, ok)
	}

	state, changed = state.BeginClaim("t1", "", 200)
	if changed {
		t.Fatal("a retry of the same acquisition must not mint a new issuance")
	}
	ticket, _ = state.Ticket("t1")
	if ticket.ClaimIssuedAt != 100 {
		t.Fatalf("retry IssuedAt = %d, want 100", ticket.ClaimIssuedAt)
	}

	state, rejected := state.RequeuedAfterLaunchReject("t1", "", "worker rejected", 300)
	if !rejected {
		t.Fatal("launch rejection was not applied")
	}
	ticket, _ = state.Ticket("t1")
	if ticket.ClaimKey != "merge/a/t1/a0/retry" || ticket.ClaimSeq != 1 || ticket.ClaimIssuedAt != 0 {
		t.Fatalf("retry identity = key=%q seq=%d issued=%d", ticket.ClaimKey, ticket.ClaimSeq, ticket.ClaimIssuedAt)
	}
	if ticket.ClaimGrantedKey != "merge/a/t1/a0" {
		t.Fatalf("rejected granted key = %q, want base key", ticket.ClaimGrantedKey)
	}

	state, changed = state.BeginClaim("t1", "", 400)
	if !changed {
		t.Fatal("a new acquisition key must mint its own first issuance")
	}
	ticket, _ = state.Ticket("t1")
	if ticket.ClaimIssuedAt != 400 {
		t.Fatalf("retry IssuedAt = %d, want 400", ticket.ClaimIssuedAt)
	}

	state, claimed := state.Claimed("t1", Claim{LeaseKey: "merge/a/t1/a0/retry", LeaseID: "lease-retry"}, 500)
	if !claimed {
		t.Fatal("grant was not committed")
	}
	key, ok := state.ReleaseKeyForTicket("t1")
	if !ok || key != "merge/a/t1/a0/retry" {
		t.Fatalf("live release key = %q, ok=%v, want exact retry key", key, ok)
	}

	state, settled := state.Settled("t1", Report{}, 600)
	if !settled {
		t.Fatal("settlement was not applied")
	}
	key, ok = state.ReleaseKeyForTicket("t1")
	if !ok || key != "merge/a/t1/a0/retry" {
		t.Fatalf("settled release key = %q, ok=%v, want exact retry key from history", key, ok)
	}
}
