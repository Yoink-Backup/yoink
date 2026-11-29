package repository_test

import (
	"testing"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// Sealing a part allocates about the part's size once: the copier and the backup jobs hold one 32 MiB part and its
// sealed copy at a time, and a buffer that grew by doubling left as much garbage again, which ran the SIEM's copier out
// of its 256 MiB (OOMKilled, 2026-11-29).
func TestSealingAPartAllocatesItsSizeOnce(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, 8<<20)
	sealed, err := repository.Seal(plain, []age.Recipient{id.Recipient()})
	if err != nil {
		t.Fatal(err)
	}
	// a buffer sized once ends within a chunk of what it holds; one that grew by doubling keeps up to as much again
	if spare := cap(sealed) - len(sealed); spare > 64<<10 {
		t.Fatalf("the sealed part keeps %d spare bytes", spare)
	}
	back, err := repository.Open(sealed, id)
	if err != nil || len(back) != len(plain) {
		t.Fatalf("the part does not open: %d bytes, %v", len(back), err)
	}
}
