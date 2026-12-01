package e2e_test

import (
	"slices"
	"testing"
)

// The server logs each change of one update message on a line of its own, with the time it logged that line: when the
// millisecond turns between the lines of one message, the message is still one change of the name. (main's pipeline
// once read the alias's one move as a deletion and a second change.)
func TestOneUpdateMessageIsOneChangeWhenItsLinesSpanAMillisecond(t *testing.T) {
	const log = `01-Dec-2026 10:53:23.172 client @0x7fb35465e000 192.0.2.1#46332/key switchover: updating zone 'example.test/IN': deleting rrset at 'shop.example.test' CNAME
01-Dec-2026 10:53:23.172 client @0x7fb35465e000 192.0.2.1#46332/key switchover: updating zone 'example.test/IN': adding an RR at 'shop.example.test' CNAME shop-source.example.test.
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: signer "switchover" approved
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: updating zone 'example.test/IN': deleting rrset at 'shop.example.test' CNAME
01-Dec-2026 10:53:48.983 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: updating zone 'example.test/IN': adding an RR at 'shop.example.test' CNAME shop-target.example.test.`
	changes := parseChanges(log)
	if len(changes) != 4 {
		t.Fatalf("%d changes: %v", len(changes), changes)
	}
	if v := dnsStable(changes, 2, 1); v != nil {
		t.Errorf("the alias's one move: %v", v)
	}
	if v := changedOnce(changes, 2, "shop.example.test", "shop-target.example.test."); v != nil {
		t.Errorf("the alias's one move: %v", v)
	}
}

// Messages are told apart by the approvals of their signatures, even when the server reuses the client's handle, two
// share a connection and their lines carry the same time.
func TestTwoUpdateMessagesAreTwoChanges(t *testing.T) {
	const log = `01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: signer "switchover" approved
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: updating zone 'example.test/IN': deleting rrset at 'shop.example.test' CNAME
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59746/key switchover: updating zone 'example.test/IN': adding an RR at 'shop.example.test' CNAME shop-target.example.test.
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59748/key switchover: signer "switchover" approved
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59748/key switchover: updating zone 'example.test/IN': deleting rrset at 'shop.example.test' CNAME
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59748/key switchover: updating zone 'example.test/IN': adding an RR at 'shop.example.test' CNAME shop-target.example.test.
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59748/key switchover: signer "switchover" approved
01-Dec-2026 10:53:48.982 client @0x7fb355c2a000 192.0.2.8#59748/key switchover: updating zone 'example.test/IN': deleting rrset at 'shop.example.test' CNAME`
	changes := parseChanges(log)
	want := []string{"shop.example.test changed 3 times", "shop.example.test was deleted by 192.0.2.8 (update 3, 01-Dec-2026 10:53:48.982 @0x7fb355c2a000)"}
	if got := dnsStable(changes, 0, 1); !slices.Equal(got, want) {
		t.Errorf("three messages: %q", got)
	}
	if v := changedOnce(changes, 0, "shop.example.test", "shop-target.example.test."); v == nil {
		t.Error("three messages passed as one change")
	}
}
