package repository

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// A point's files are cut into chunks by their content, so that a byte inserted or removed early in a file moves no
// boundary after the next one and the chunks after it are found again in the next point (content-defined chunking, as
// restic and Borg do). The chunker is FastCDC (Xia et al., "FastCDC: a Fast and Efficient Content-Defined Chunking
// Approach for Data Deduplication", USENIX ATC 2016): a gear hash that shifts one bit and adds a table value per byte,
// so a boundary depends only on the last 64 bytes, with normalized chunking (a harder cut condition before the average
// size, an easier one after it), which narrows the sizes around the average. It is several times faster than a Rabin
// fingerprint with the same deduplication.
//
// The bounds are restic's: at least 512 KiB, on average 1 MiB, at most 8 MiB. Every chunk costs one object write, one
// age header and one entry of the point's chunk index, about half a kilobyte and one request; at 1 MiB that is
// 0.05 % and about a thousand writes per GiB, while a changed row of a dump still costs only about one chunk.
// Smaller chunks find more of a file again but multiply the requests and the index; larger ones change with every
// edit nearby.
//
// The gear table is keyed: derived from a key per namespace (ChunkerKey), so the chunk sizes, which the stored objects'
// sizes show, cannot be used to recognize a known file by its boundaries. The same key always cuts the same content at
// the same places, which is what lets a data set's points share their chunks.
const (
	MinChunk = 512 << 10
	AvgChunk = 1 << 20
	MaxChunk = 8 << 20
	// ChunkerName names the chunking in a point's chunk index: another algorithm, bound or table derivation is
	// another name, and a seal reuses no chunk of an index cut by another.
	ChunkerName = "fastcdc-gear64-hmac-sha256/512k-1m-8m"
)

// The cut masks: the hash's high bits, which depend on the last 22 and 18 bytes, two bits more and two bits fewer than
// the average's 20 (FastCDC's normalization level 2).
const (
	maskSmall uint64 = ((1 << 22) - 1) << (64 - 22)
	maskLarge uint64 = ((1 << 18) - 1) << (64 - 18)
)

// Chunker cuts a stream into content-defined chunks.
type Chunker struct {
	r    io.Reader
	gear [256]uint64
	buf  []byte
	// start and end delimit the bytes read but not yet returned
	start, end int
	eof        bool
}

// NewChunker cuts r with the gear table that key derives.
func NewChunker(r io.Reader, key []byte) *Chunker {
	c := &Chunker{r: r, buf: make([]byte, 2*MaxChunk)}
	mac := hmac.New(sha256.New, key)
	for i := range c.gear {
		mac.Reset()
		mac.Write([]byte{byte(i)})
		c.gear[i] = binary.BigEndian.Uint64(mac.Sum(nil))
	}
	return c
}

// Next returns the next chunk, valid until the next call, or io.EOF after the last.
func (c *Chunker) Next() ([]byte, error) {
	if err := c.fill(); err != nil {
		return nil, err
	}
	n := c.end - c.start
	if n == 0 {
		return nil, io.EOF
	}
	cut := c.cut(c.buf[c.start:c.end])
	chunk := c.buf[c.start : c.start+cut]
	c.start += cut
	return chunk, nil
}

// fill reads until a whole largest chunk lies in the buffer or the stream ends. It moves the unread bytes to the
// buffer's start only once a largest chunk no longer fits behind them, about once per largest chunk read: moving them
// before every chunk moved most of a largest chunk per chunk, seven times the stream at the average chunk.
func (c *Chunker) fill() error {
	if c.end-c.start >= MaxChunk || c.eof {
		return nil
	}
	if c.start > len(c.buf)-MaxChunk {
		c.end = copy(c.buf, c.buf[c.start:c.end])
		c.start = 0
	}
	for c.end-c.start < MaxChunk && !c.eof {
		n, err := c.r.Read(c.buf[c.end:])
		c.end += n
		switch {
		case errors.Is(err, io.EOF):
			c.eof = true
		case err != nil:
			return err
		}
	}
	return nil
}

// cut is the length of the chunk that begins data.
func (c *Chunker) cut(data []byte) int {
	n := len(data)
	if n <= MinChunk {
		return n
	}
	n = min(n, MaxChunk)
	normal := min(n, AvgChunk)
	var h uint64
	i := MinChunk
	for ; i < normal; i++ {
		h = h<<1 + c.gear[data[i]]
		if h&maskSmall == 0 {
			return i + 1
		}
	}
	for ; i < n; i++ {
		h = h<<1 + c.gear[data[i]]
		if h&maskLarge == 0 {
			return i + 1
		}
	}
	return n
}
