package store_test

import (
	"bytes"
	"context"
	"io"
	"math"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// summing is a store whose OpenChecked serves the bodies in turn, with the checksum given, "" for a backend that keeps
// none; it counts the opens.
type summing struct {
	bodies   [][]byte
	checksum string
	opens    int
}

func (s *summing) OpenChecked(context.Context, string) (io.ReadCloser, int64, string, error) {
	body := s.bodies[min(s.opens, len(s.bodies)-1)]
	s.opens++
	return io.NopCloser(bytes.NewReader(body)), int64(len(body)), s.checksum, nil
}

func TestOpenSummedTakesTheChecksumTheBackendStored(t *testing.T) {
	src := &summing{bodies: [][]byte{[]byte("part")}, checksum: store.Checksum([]byte("part"))}
	r, size, sum, err := store.OpenSummed(context.Background(), src, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, _ := io.ReadAll(r)
	if string(got) != "part" || size != 4 || sum != store.Checksum([]byte("part")) || src.opens != 1 {
		t.Fatalf("read %q, size %d, sum %q in %d opens", got, size, sum, src.opens)
	}
}

func TestOpenSummedReadsAnObjectOnceMoreWhenTheBackendKeepsNoChecksum(t *testing.T) {
	src := &summing{bodies: [][]byte{[]byte("part")}}
	r, size, sum, err := store.OpenSummed(context.Background(), src, "k")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, _ := io.ReadAll(r)
	if string(got) != "part" || size != 4 || sum != store.Checksum([]byte("part")) || src.opens != 2 {
		t.Fatalf("read %q, size %d, sum %q in %d opens", got, size, sum, src.opens)
	}
}

func TestOpenSummedRefusesAnObjectThatChangesBetweenItsReads(t *testing.T) {
	src := &summing{bodies: [][]byte{[]byte("part"), []byte("longer part")}}
	if _, _, _, err := store.OpenSummed(context.Background(), src, "k"); err == nil {
		t.Fatal("an object whose length changed between the reads was opened")
	}
}

func TestReadLimitedWithMaximumLimit(t *testing.T) {
	got, err := store.ReadLimited(bytes.NewBufferString("part"), math.MaxInt64)
	if err != nil || string(got) != "part" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// An upload's checksums are those its backend verifies, and every one when the backend is not known: the SHA-256 is
// always among them, as the manifests record it.
func TestAnUploadCarriesTheChecksumsItsBackendVerifies(t *testing.T) {
	body := []byte("sealed")
	all := store.SumsOf(body)
	for _, c := range []struct {
		checksums []string
		want      store.Sums
	}{
		{[]string{store.SHA256}, store.Sums{SHA256: all.SHA256}},
		{[]string{store.MD5}, all},
		{nil, all},
	} {
		if got := store.SumsFor(body, c.checksums); got != c.want {
			t.Errorf("for %v: %+v, want %+v", c.checksums, got, c.want)
		}
	}
}
