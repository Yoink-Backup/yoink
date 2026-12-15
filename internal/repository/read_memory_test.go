package repository_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// allocated is how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Opening a part allocates its plaintext once: a restore decrypts every chunk it serves, and a buffer that grew by
// doubling, beside a buffer per 64 KiB of the age payload, allocated and cleared about three times the plaintext.
func TestOpeningAPartAllocatesItsPlaintextOnce(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, 8<<20)
	sealed, err := repository.Seal(plain, []age.Recipient{id.Recipient()})
	if err != nil {
		t.Fatal(err)
	}
	var back []byte
	n := allocated(func() { back, err = repository.Open(sealed, id) })
	if err != nil || len(back) != len(plain) {
		t.Fatalf("the part does not open: %d bytes, %v", len(back), err)
	}
	if budget := uint64(len(plain) + 256<<10); n > budget {
		t.Fatalf("opening %d bytes allocated %d, more than %d", len(plain), n, budget)
	}
}

// storedChunk is a chunk of plain as a seal stores it: compressed, encrypted to id, and indexed.
func storedChunk(t testing.TB, plain []byte, id *age.X25519Identity) ([]byte, repository.Chunk) {
	t.Helper()
	stored, alg, err := repository.Compress(plain, repository.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := repository.Seal(stored, []age.Recipient{id.Recipient()})
	if err != nil {
		t.Fatal(err)
	}
	sum, storedSum := sha256.Sum256(plain), sha256.Sum256(stored)
	return sealed, repository.Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(plain)), Compression: alg,
		StoredSize: int64(len(stored)), StoredSHA256: hex.EncodeToString(storedSum[:]), ID: "chunk",
		Parts: []repository.ObjectPart{{Name: "chunk.0", Size: int64(len(sealed)), SHA256: store.Checksum(sealed)}}}
}

// rows are n bytes like a table's dump, which compresses about as a database's does.
func rows(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed))
	var b strings.Builder
	for b.Len() < n {
		fmt.Fprintf(&b, "%d\torder-%08x\t%d.%02d\tshipped\n", r.Uint32(), r.Uint32(), r.IntN(10000), r.IntN(100))
	}
	return []byte(b.String()[:n])
}

// A chunk's stored copy opens only as the index names it: its size and SHA-256 are checked before it is decrypted, so
// no reader of a chunk can skip that check.
func TestAStoredChunkOpensOnlyAsIndexed(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	plain := rows(1, 1<<20)
	sealed, c := storedChunk(t, plain, id)
	stored, err := repository.OpenStored(sealed, c, id)
	if err != nil || int64(len(stored)) != c.StoredSize {
		t.Fatalf("the chunk does not open: %d bytes, %v", len(stored), err)
	}
	if got, err := repository.Decompress(stored, c); err != nil || string(got) != string(plain) {
		t.Fatalf("the chunk does not come back: %v", err)
	}
	// another valid copy encrypted to the same key: it decrypts, but it is not the indexed one
	other, _ := storedChunk(t, plain, id)
	if _, err := repository.OpenStored(other, c, id); err == nil {
		t.Fatal("a stored copy the index does not name opened")
	}
	if _, err := repository.OpenStored(sealed[:len(sealed)-1], c, id); err == nil {
		t.Fatal("a cut stored copy opened")
	}
	wrongSize := c
	wrongSize.StoredSize++
	if _, err := repository.OpenStored(sealed, wrongSize, id); err == nil {
		t.Fatal("a stored copy of another size than indexed opened")
	}
}

// BenchmarkReadingAChunk reads 1 MiB chunks of a table's dump as a restore does: the stored copy checked and
// decrypted, decompressed and checked. Its MB/s are of the chunks' bytes.
func BenchmarkReadingAChunk(b *testing.B) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		b.Fatal(err)
	}
	plain := rows(2, 1<<20)
	sealed, c := storedChunk(b, plain, id)
	b.SetBytes(int64(len(plain)))
	b.ReportAllocs()
	for b.Loop() {
		stored, err := repository.OpenStored(sealed, c, id)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := repository.Decompress(stored, c); err != nil {
			b.Fatal(err)
		}
	}
}
