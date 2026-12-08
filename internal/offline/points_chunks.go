package offline

import (
	"bytes"
	"context"
	"errors"
	"io"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A chunked point's files (repository/chunks.go) are read from their chunks into the archive that is written, as
// point/<path>, so the archive holds them as an earlier point's did.

// pointChunks decrypts a point's archive, reads its chunk index and checks that it references exactly the manifest's
// References.
func pointChunks(ctx context.Context, get repository.Getter, m *repository.Manifest, id *age.X25519Identity) (*repository.ChunkIndex, error) {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, w, id)
		_ = w.CloseWithError(err)
		done <- err
	}()
	chunks, err := repository.ReadChunkIndex(r, m.Checks)
	if _, drain := io.Copy(io.Discard, r); err == nil {
		err = drain
	}
	_ = r.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
		return nil, err
	}
	var all []repository.StoredObject
	if chunks != nil {
		all = chunks.Objects()
	}
	if err := checkIndexParts(all, m); err != nil {
		return nil, err
	}
	return chunks, nil
}

// expandPoint writes a point's archive to w with its chunk index expanded into its files, each chunk read from the
// sites, decrypted and checked.
func expandPoint(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, w io.Writer, id *age.X25519Identity) error {
	r, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, pw, id)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	read := func(ctx context.Context, x *repository.ChunkIndex, i int) ([]byte, error) {
		var b bytes.Buffer
		if err := writeObject(ctx, sites, m.DataSet, x.Chunks[i].Object(), &b, id); err != nil {
			return nil, keyless(err)
		}
		return b.Bytes(), nil
	}
	err := repository.Expand(ctx, r, w, m.Checks, read)
	_ = r.CloseWithError(err)
	return errors.Join(err, <-done)
}

// verifyPoint reads and checks every chunk of a point's files, writing nothing.
func verifyPoint(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, id *age.X25519Identity) error {
	if _, err := pointChunks(ctx, get, m, id); err != nil {
		return err
	}
	if m.Checks[repository.ChunksCheck] == "" {
		return nil
	}
	return expandPoint(ctx, get, sites, m, io.Discard, id)
}
