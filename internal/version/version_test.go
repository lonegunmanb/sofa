package version

import "testing"

func TestDefaults(t *testing.T) {
	if Version != "dev" {
		t.Fatalf("Version = %q, want dev", Version)
	}
	if Commit != "none" {
		t.Fatalf("Commit = %q, want none", Commit)
	}
	if Date != "unknown" {
		t.Fatalf("Date = %q, want unknown", Date)
	}

	info := Info()
	if info.Version != Version || info.Commit != Commit || info.Date != Date {
		t.Fatalf("Info() = %+v, want current package variables", info)
	}
}

func TestInjectedBuildInfo(t *testing.T) {
	oldVersion, oldCommit, oldDate := Version, Commit, Date
	t.Cleanup(func() { Version, Commit, Date = oldVersion, oldCommit, oldDate })

	Version = "v1.2.3"
	Commit = "abc1234"
	Date = "2026-12-10T00:00:00Z"

	info := Info()
	if info.Version != "v1.2.3" || info.Commit != "abc1234" || info.Date != "2026-12-10T00:00:00Z" {
		t.Fatalf("Info() = %+v, want injected values", info)
	}
	if got, want := info.String(), "sofa v1.2.3 (commit=abc1234, date=2026-12-10T00:00:00Z)"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
