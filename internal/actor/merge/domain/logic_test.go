package domain_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/merge/domain"
)

func TestTicketKeyMatches(t *testing.T) {
	t.Parallel()
	base := domain.TicketKey{
		RunID:          "run-1",
		MergeNodeAddr:  "merge.int",
		MergeEpoch:     3,
		SourceNodeAddr: "worker.a",
		SourceEpoch:    5,
	}
	cases := []struct {
		name   string
		mutate func(*domain.TicketKey)
		want   bool
	}{
		{name: "identical", mutate: func(*domain.TicketKey) {}, want: true},
		{name: "run differs", mutate: func(k *domain.TicketKey) { k.RunID = "run-2" }},
		{name: "merge addr differs", mutate: func(k *domain.TicketKey) { k.MergeNodeAddr = "merge.other" }},
		{name: "merge epoch differs", mutate: func(k *domain.TicketKey) { k.MergeEpoch = 4 }},
		{name: "source addr differs", mutate: func(k *domain.TicketKey) { k.SourceNodeAddr = "worker.b" }},
		{name: "source epoch differs", mutate: func(k *domain.TicketKey) { k.SourceEpoch = 6 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			other := base
			tc.mutate(&other)
			if got := base.Matches(other); got != tc.want {
				t.Fatalf("Matches() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeKeyTrimsIdentityFields(t *testing.T) {
	t.Parallel()
	got := domain.NormalizeKey(domain.TicketKey{
		RunID:          "  run-1\t",
		MergeNodeAddr:  " merge.int\n",
		MergeEpoch:     7,
		SourceNodeAddr: " worker.a  ",
		SourceEpoch:    9,
	})
	want := domain.TicketKey{
		RunID:          "run-1",
		MergeNodeAddr:  "merge.int",
		MergeEpoch:     7,
		SourceNodeAddr: "worker.a",
		SourceEpoch:    9,
	}
	if got != want {
		t.Fatalf("NormalizeKey() = %+v, want %+v", got, want)
	}
	if !domain.NormalizeKey(got).Matches(got) {
		t.Fatal("NormalizeKey must be idempotent")
	}
}

func TestCancelFilterMatches(t *testing.T) {
	t.Parallel()
	key := domain.TicketKey{RunID: "run-1", MergeNodeAddr: "merge.int", SourceNodeAddr: "worker.a"}
	cases := []struct {
		name   string
		filter domain.CancelFilter
		want   bool
	}{
		{name: "run only is a wildcard on both addresses", filter: domain.CancelFilter{RunID: "run-1"}, want: true},
		{name: "matching merge addr", filter: domain.CancelFilter{RunID: "run-1", MergeNodeAddr: "merge.int"}, want: true},
		{name: "other merge addr", filter: domain.CancelFilter{RunID: "run-1", MergeNodeAddr: "merge.other"}},
		{name: "matching source addr", filter: domain.CancelFilter{RunID: "run-1", SourceNodeAddr: "worker.a"}, want: true},
		{name: "other source addr", filter: domain.CancelFilter{RunID: "run-1", SourceNodeAddr: "worker.b"}},
		{name: "other run", filter: domain.CancelFilter{RunID: "run-2"}},
		{name: "padded run matches", filter: domain.CancelFilter{RunID: " run-1 "}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.filter.Matches(key); got != tc.want {
				t.Fatalf("Matches() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClaimKeyIsDeterministicPerAttempt(t *testing.T) {
	t.Parallel()
	first := domain.NextClaimKey("merge-actor", "req-1", 0)
	if first != domain.ClaimKey("merge-actor", "req-1", 1) {
		t.Fatalf("NextClaimKey(attempts=0) = %q, want ClaimKey(attempt=1)", first)
	}
	if first != "merge/merge-actor/req-1/a1" {
		t.Fatalf("ClaimKey() = %q", first)
	}
	if again := domain.NextClaimKey("merge-actor", "req-1", 0); again != first {
		t.Fatalf("ClaimKey must be stable across calls: %q != %q", again, first)
	}
	if second := domain.NextClaimKey("merge-actor", "req-1", 1); second == first {
		t.Fatalf("a retry must produce a new claim key, both were %q", second)
	}
	if other := domain.NextClaimKey("other-actor", "req-1", 0); other == first {
		t.Fatalf("a different actor must not reuse %q", other)
	}
}

func TestLatestStamp(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		epoch     uint64
		latest    uint64
		latestSHA string
		noticeSHA string
		succeeded bool
		wantSHA   string
		wantStamp bool
	}{
		{
			name:  "same epoch success takes the newest tip",
			epoch: 2, latest: 2, latestSHA: "shaNew", noticeSHA: "shaOld", succeeded: true,
			wantSHA: "shaNew", wantStamp: true,
		},
		{
			name:  "cross epoch success keeps its own sha",
			epoch: 1, latest: 2, latestSHA: "shaNew", noticeSHA: "shaOld", succeeded: true,
			wantSHA: "shaOld",
		},
		{
			name:  "failure keeps its own sha",
			epoch: 2, latest: 2, latestSHA: "shaNew", noticeSHA: "shaOld",
			wantSHA: "shaOld",
		},
		{
			name:  "blank latest tip keeps its own sha",
			epoch: 2, latest: 2, latestSHA: "   ", noticeSHA: "shaOld", succeeded: true,
			wantSHA: "shaOld",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sha, stamped := domain.LatestStamp(tc.epoch, tc.latest, tc.latestSHA, tc.noticeSHA, tc.succeeded)
			if sha != tc.wantSHA || stamped != tc.wantStamp {
				t.Fatalf("LatestStamp() = (%q, %v), want (%q, %v)", sha, stamped, tc.wantSHA, tc.wantStamp)
			}
		})
	}
}

func TestAdvanceLatestTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		epoch     uint64
		sha       string
		ticketEp  uint64
		candidate string
		wantEpoch uint64
		wantSHA   string
	}{
		{name: "empty candidate never rewinds", epoch: 4, sha: "sha4", ticketEp: 2, candidate: "", wantEpoch: 4, wantSHA: "sha4"},
		{name: "padded candidate never rewinds", epoch: 4, sha: "sha4", ticketEp: 2, candidate: "  ", wantEpoch: 4, wantSHA: "sha4"},
		{name: "candidate advances the tip", epoch: 4, sha: "sha4", ticketEp: 5, candidate: "sha5", wantEpoch: 5, wantSHA: "sha5"},
		{name: "fresh state takes the candidate", epoch: 0, sha: "", ticketEp: 1, candidate: "sha1", wantEpoch: 1, wantSHA: "sha1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotEpoch, gotSHA := domain.AdvanceLatestTarget(tc.epoch, tc.sha, tc.ticketEp, tc.candidate)
			if gotEpoch != tc.wantEpoch || gotSHA != tc.wantSHA {
				t.Fatalf("AdvanceLatestTarget() = (%d, %q), want (%d, %q)", gotEpoch, gotSHA, tc.wantEpoch, tc.wantSHA)
			}
		})
	}
}
