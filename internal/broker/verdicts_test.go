package broker

import (
	"testing"
	"time"
)

func TestAVerdictCountsOnlyUntilItExpires(t *testing.T) {
	var v verdicts
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	if _, _, ok := v.review("token", now); ok || v.allowed("ns/ds/", now) {
		t.Fatal("a verdict nobody kept counted")
	}
	v.keepReview("token", "shop", "yoink-seal", now)
	v.keepAllowed("shop/orders/", now)
	if ns, account, ok := v.review("token", now.Add(VerdictsFor-time.Second)); !ok || ns != "shop" || account != "yoink-seal" {
		t.Fatal("a fresh review did not count")
	}
	if _, _, ok := v.review("other", now); ok || !v.allowed("shop/orders/", now) || v.allowed("shop/other/", now) {
		t.Fatal("a verdict counted for another token or run")
	}
	later := now.Add(VerdictsFor)
	if _, _, ok := v.review("token", later); ok || v.allowed("shop/orders/", later) {
		t.Fatal("an expired verdict counted")
	}
	v.keepReview("fresh", "shop", "yoink-seal", later)
	if len(v.reviews) != 1 || len(v.runs) != 0 {
		t.Fatalf("expired verdicts were kept: %d reviews, %d runs", len(v.reviews), len(v.runs))
	}
}
