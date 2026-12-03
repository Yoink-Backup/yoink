package web

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// A change test says in the list that it tests a procedure's content digest, by the digest's start.
func TestAChangeTestSaysWhyItRan(t *testing.T) {
	r := runView{Run: statusview.Run{Trigger: statusview.Trigger{By: "change", Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}}
	if got, want := r.Why(), "Change test of the procedure's content digest 0123456789ab"; got != want {
		t.Fatalf("Why() = %q, want %q", got, want)
	}
}
