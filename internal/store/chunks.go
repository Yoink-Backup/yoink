package store

import (
	"bufio"
	"errors"
	"io"
	"iter"
	"math"
)

// Chunk is part of a streamed upload. Data is valid until the iteration advances.
type Chunk struct {
	Data  []byte
	Final bool
}

// Chunks reads an upload in chunks of at most size bytes. One byte of lookahead
// distinguishes a full final chunk from an interrupted source. An empty upload
// yields one empty final chunk so the driver can still commit the object.
func Chunks(src io.Reader, size int) iter.Seq2[Chunk, error] {
	return func(yield func(Chunk, error) bool) {
		if size <= 0 || size == math.MaxInt {
			yield(Chunk{}, errors.New("invalid upload chunk size"))
			return
		}
		r := bufio.NewReaderSize(src, size+1)
		for {
			data, err := r.Peek(size + 1)
			if err == io.EOF {
				yield(Chunk{Data: data, Final: true}, nil)
				return
			}
			if err != nil {
				yield(Chunk{}, err)
				return
			}
			if !yield(Chunk{Data: data[:size]}, nil) {
				return
			}
			_, _ = r.Discard(size) // Peek already buffered the entire chunk.
		}
	}
}
