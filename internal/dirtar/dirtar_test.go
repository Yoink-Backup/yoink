package dirtar

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
)

func digest(b string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(b))) }

// capture writes a step's tar of a directory artifact: regular members with bodies, a directory member and carried
// members.
func capture(t *testing.T, members []struct{ name, body string }, carried []File) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "objects/", Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.name, Size: int64(len(m.body)), Mode: 0o600, Format: tar.FormatPAX,
			PAXRecords: map[string]string{"YOINK.sha256": "ignored"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, m.body); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range carried {
		if err := w.WriteHeader(CarryHeader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestAStepsTarListsItsFilesWithCarriedOnesAndAnyOrder(t *testing.T) {
	raw := capture(t, []struct{ name, body string }{{"objects/b", "bee"}, {"index.json", "{}"}},
		[]File{{Path: "objects/a", Size: 5, Digest: digest("apple")}})
	var seen []string
	files, err := Read(bytes.NewReader(raw), func(f File, carried bool, body io.Reader) error {
		seen = append(seen, fmt.Sprintf("%s %v", f.Path, carried))
		if carried {
			if body != nil {
				t.Errorf("a carried file %s has a body", f.Path)
			}
			return nil
		}
		_, err := io.Copy(io.Discard, body)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(seen, ","); got != "objects/b false,index.json false,objects/a true" {
		t.Errorf("the members in stream order: %s", got)
	}
	want := []File{{"index.json", 2, digest("{}")}, {Path: "objects/a", Size: 5, Digest: digest("apple")}, {Path: "objects/b", Size: 3, Digest: digest("bee")}}
	if fmt.Sprint(files) != fmt.Sprint(want) {
		t.Errorf("the listing is %v, want %v in path order", files, want)
	}
}

// A reader that hashes each file's bytes itself, as the seal does for its index, hands the listing its SHA-256 instead
// of Read hashing every byte a second time.
func TestAReaderThatHashesItsFilesGivesTheListingTheirDigests(t *testing.T) {
	raw := capture(t, []struct{ name, body string }{{"objects/b", "bee"}, {"index.json", "{}"}},
		[]File{{Path: "objects/a", Size: 5, Digest: digest("apple")}})
	files, err := ReadDigested(bytes.NewReader(raw), func(f File, carried bool, body io.Reader) (string, error) {
		if carried {
			return f.Digest, nil
		}
		b, err := io.ReadAll(body)
		return digest(string(b)), err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []File{{"index.json", 2, digest("{}")}, {Path: "objects/a", Size: 5, Digest: digest("apple")}, {Path: "objects/b", Size: 3, Digest: digest("bee")}}
	if fmt.Sprint(files) != fmt.Sprint(want) {
		t.Errorf("the listing is %v, want %v", files, want)
	}
	// a digest that is no SHA-256, or a body left unread, fails
	if _, err := ReadDigested(bytes.NewReader(raw), func(File, bool, io.Reader) (string, error) { return "md5:x", nil }); err == nil {
		t.Error("took a digest that is no SHA-256")
	}
	if _, err := ReadDigested(bytes.NewReader(raw), func(f File, _ bool, _ io.Reader) (string, error) { return digest("x"), nil }); err == nil {
		t.Error("took a file its reader did not read")
	}
}

func TestATarThatLeavesItsDirectoryRepeatsAFileOrHoldsALinkIsRefused(t *testing.T) {
	for name, hdr := range map[string]*tar.Header{
		"parent":   {Typeflag: tar.TypeReg, Name: "../x"},
		"absolute": {Typeflag: tar.TypeReg, Name: "/x"},
		"dot":      {Typeflag: tar.TypeReg, Name: "a/./x"},
		"space":    {Typeflag: tar.TypeReg, Name: "a b"},
		"link":     {Typeflag: tar.TypeSymlink, Name: "x", Linkname: "y"},
		"carried with bytes": {Typeflag: tar.TypeReg, Name: "x", Size: 1, Format: tar.FormatPAX,
			PAXRecords: map[string]string{CarryDigest: digest("a"), CarrySize: "1"}},
		"carried without size": {Typeflag: tar.TypeReg, Name: "x", Format: tar.FormatPAX, PAXRecords: map[string]string{CarryDigest: digest("a")}},
	} {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		_ = w.WriteHeader(hdr)
		_, _ = w.Write(make([]byte, hdr.Size))
		_ = w.Close()
		if _, err := Read(&b, func(File, bool, io.Reader) error { return nil }); err == nil {
			t.Errorf("%s: a tar was taken", name)
		}
	}
	raw := capture(t, []struct{ name, body string }{{"x", "1"}, {"x", "2"}}, nil)
	if _, err := Read(bytes.NewReader(raw), func(f File, _ bool, body io.Reader) error { _, err := io.Copy(io.Discard, body); return err }); err == nil {
		t.Error("a file twice was taken")
	}
}

func TestTheReadBackIsTheCanonicalTarOfTheListingAndItsCounterAgrees(t *testing.T) {
	files := []File{{Path: "objects/b", Size: 3, Digest: digest("bee")}, {"index.json", 2, digest("{}")}}
	bodies := map[string]string{"objects/b": "bee", "index.json": "{}"}
	var b bytes.Buffer
	if err := Write(&b, files, func(f File, w io.Writer) error { _, err := io.WriteString(w, bodies[f.Path]); return err }); err != nil {
		t.Fatal(err)
	}
	if int64(b.Len()) != Size(files) {
		t.Errorf("the tar has %d bytes, Size says %d", b.Len(), Size(files))
	}
	r := tar.NewReader(bytes.NewReader(b.Bytes()))
	var names []string
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode != 0o644 || !h.ModTime.Equal(canonicalTime) || len(h.PAXRecords) != 0 {
			t.Errorf("%s is no canonical member: %+v", h.Name, h)
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "index.json,objects/b" {
		t.Errorf("the read-back's members are %v, not in path order", names)
	}
	c := NewCounter()
	if _, err := c.Write(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	got, err := c.Result()
	if err != nil {
		t.Fatal(err)
	}
	if got.Bytes != Size(files) || got.Digest != ListingDigest(files) || c.Bytes() != int64(b.Len()) {
		t.Errorf("the counter says %+v, want %d bytes and %s", got, Size(files), ListingDigest(files))
	}
	// the same listing in any order has the same digest; another file's digest another
	if ListingDigest([]File{files[1], files[0]}) != ListingDigest(files) || ListingDigest(files[:1]) == ListingDigest(files) {
		t.Error("the listing digest depends on order or ignores a file")
	}
}

func TestACountersResultOfAStepsCaptureCountsTheCanonicalSizeAndCarriedFiles(t *testing.T) {
	carried := File{Path: "objects/a", Size: 5, Digest: digest("apple")}
	raw := capture(t, []struct{ name, body string }{{"objects/b", "bee"}}, []File{carried})
	c := NewCounter()
	for _, chunk := range [][]byte{raw[:100], raw[100:]} {
		if _, err := c.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.Result()
	if err != nil {
		t.Fatal(err)
	}
	files := []File{carried, {Path: "objects/b", Size: 3, Digest: digest("bee")}}
	if got.Bytes != Size(files) || got.Digest != ListingDigest(files) {
		t.Errorf("the counter says %+v", got)
	}
	bad := NewCounter()
	_, _ = bad.Write([]byte("no tar at all, but long enough to be read as one block of something...."))
	if _, err := bad.Result(); err == nil {
		t.Error("a stream that is no tar was counted")
	}
}

// A listing's digest, which it hashes a file at a time, is the SHA-256 of the sorted listing's JSON as json.Marshal
// writes it: of no listing, an empty one and one whose paths JSON escapes.
func TestAListingsDigestIsTheDigestOfItsMarshaledSortedFiles(t *testing.T) {
	for name, files := range map[string][]File{
		"none":  nil,
		"empty": {},
		"some":  {{Path: "b/<x>&y", Size: 3, Digest: digest("abc")}, {Path: "a", Size: 0, Digest: digest("")}},
	} {
		raw, err := json.Marshal(Sorted(files))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := ListingDigest(files), fmt.Sprintf("sha256:%x", sha256.Sum256(raw)); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

// BenchmarkCounter counts a read-back of large and small files written in pieces of 1 MiB, as a step's runner writes
// its input.
func BenchmarkCounter(b *testing.B) {
	var files []File
	body := map[string][]byte{}
	for i := range 64 {
		size := 64 << 10
		if i%8 == 0 {
			size = 8 << 20
		}
		data := bytes.Repeat([]byte{byte(i)}, size)
		f := File{Path: fmt.Sprintf("objects/%03d", i), Size: int64(size), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(data))}
		files = append(files, f)
		body[f.Path] = data
	}
	var tarred bytes.Buffer
	if err := Write(&tarred, files, func(f File, w io.Writer) error { _, err := w.Write(body[f.Path]); return err }); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(tarred.Len()))
	for b.Loop() {
		c := NewCounter()
		if _, err := io.CopyBuffer(struct{ io.Writer }{c}, bytes.NewReader(tarred.Bytes()), make([]byte, 1<<20)); err != nil {
			b.Fatal(err)
		}
		if _, err := c.Result(); err != nil {
			b.Fatal(err)
		}
	}
}

// benchTar is a capture's tar of 16 files of 4 MiB.
func benchTar(b *testing.B) []byte {
	b.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	body := bytes.Repeat([]byte("0123456789abcdef"), 4<<16)
	for i := range 16 {
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("objects/%02d", i), Size: int64(len(body)), Mode: 0o644}); err != nil {
			b.Fatal(err)
		}
		_, _ = w.Write(body)
	}
	_ = w.Close()
	return out.Bytes()
}

// BenchmarkReadOfAHashingReader reads a capture's tar as the seal does, whose own index needs each file's SHA-256:
// through Read, which hashes every file again, and through ReadDigested, which takes the reader's.
func BenchmarkReadOfAHashingReader(b *testing.B) {
	raw := benchTar(b)
	hashed := func(body io.Reader) (string, error) {
		h := sha256.New()
		_, err := io.Copy(h, body)
		return fmt.Sprintf("sha256:%x", h.Sum(nil)), err
	}
	b.Run("Read", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			if _, err := Read(bytes.NewReader(raw), func(_ File, _ bool, body io.Reader) error { _, err := hashed(body); return err }); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ReadDigested", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		for b.Loop() {
			if _, err := ReadDigested(bytes.NewReader(raw), func(_ File, _ bool, body io.Reader) (string, error) { return hashed(body) }); err != nil {
				b.Fatal(err)
			}
		}
	})
}
