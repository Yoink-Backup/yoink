package procedure

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// CarryableEnv names, in a capture step's environment, the file of /work that lists what the step may carry into a
// directory artifact (dirtar.Listing): the files of the data set's newest point below the artifact whose stored
// chunks the new point may still reference. It lists none when the data set has no point yet.
const CarryableEnv = "YOINK_CARRYABLE"

// StdinListingEnv names, in the environment of a step that reads a directory artifact on standard input, the file of
// /work that lists the artifact's files (dirtar.Listing: each file's path, size and SHA-256) as the point records them.
// The runner checks the listing against the point's record of the artifact before the program starts and writes it
// read-only; it checks every byte it hands on against it too, so a program may compare its own record of a file's
// SHA-256 with the listing's instead of hashing the file again.
const StdinListingEnv = "YOINK_STDIN_LISTING"

// listingMode is the mode of the listing's file: the program reads it, and nothing in the step writes it again.
const listingMode = 0o444

// tally counts and checks what passes through a step's stream: a file's length and SHA-256, or a directory's
// read-back length and listing digest (internal/dirtar).
type tally interface {
	io.Writer
	Bytes() int64
	Result() stream.Result
}

func newTally(directory bool) tally {
	if directory {
		return &directoryTally{c: dirtar.NewCounter()}
	}
	return stream.NewCounter()
}

// directoryTally is a directory's tally: the tar's bytes as they pass, and once it ended, its listing.
type directoryTally struct {
	c    *dirtar.Counter
	done *stream.Result
}

func (d *directoryTally) Write(p []byte) (int, error) { return d.c.Write(p) }

func (d *directoryTally) Bytes() int64 { return d.c.Bytes() }

// Result is the directory's read-back length and listing digest, or why what passed is no directory's tar; it ends
// the tally.
func (d *directoryTally) Result() stream.Result {
	if d.done == nil {
		r, err := d.c.Result()
		res := stream.Result{Bytes: r.Bytes, Digest: r.Digest}
		if err != nil {
			res = stream.Result{Error: err.Error(), Class: string(failure.VerifyMismatch)}
		}
		d.done = &res
	}
	return *d.done
}

// writeCarryable asks the seal which files of the newest point the capture of the directory artifact at path may
// carry and writes the listing to a new file of /work; it answers the file's name there.
func writeCarryable(ctx context.Context, streams stream.Endpoint, path string, work *os.Root) (string, error) {
	in, err := streams.Open(ctx, stream.Request{Direction: stream.Carryable, Path: path, Directory: true})
	if err != nil {
		return "", fmt.Errorf("the files %s may carry: %w", path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(in, stream.MaxListing+1))
	_ = in.Close()
	if err == nil && len(raw) > stream.MaxListing {
		err = fmt.Errorf("the listing exceeds %d bytes", stream.MaxListing)
	}
	if err != nil {
		return "", fmt.Errorf("the files %s may carry: %w", path, err)
	}
	if r, ok, err := in.Result(ctx); err == nil && ok && r.Err() != nil {
		return "", fmt.Errorf("the files %s may carry: %w", path, r.Err())
	}
	name := ".yoink-carryable-" + rand.Text() + ".json"
	if err := work.WriteFile(name, raw, stepFileMode); err != nil {
		return "", err
	}
	return name, nil
}

// writeListing asks the fetch's server for the listing of the directory artifact want, checks it against want's
// read-back length and listing digest, and writes it to a new read-only file of /work; it answers the file's name
// there, or "" where the endpoint has no listing (a replay's standard input).
func writeListing(ctx context.Context, streams stream.Endpoint, want Input, work *os.Root) (string, error) {
	in, err := streams.Open(ctx, stream.Request{Direction: stream.Listing, Path: want.Path, Directory: true})
	if errors.Is(err, stream.ErrNoListing) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("the listing of %s: %w", want.Path, err)
	}
	raw, err := io.ReadAll(io.LimitReader(in, stream.MaxListing+1))
	_ = in.Close()
	if err == nil && len(raw) > stream.MaxListing {
		err = fmt.Errorf("the listing exceeds %d bytes", stream.MaxListing)
	}
	if err != nil {
		return "", fmt.Errorf("the listing of %s: %w", want.Path, err)
	}
	if r, ok, err := in.Result(ctx); err == nil && ok && r.Err() != nil {
		return "", fmt.Errorf("the listing of %s: %w", want.Path, classed(r))
	}
	var listed dirtar.Listing
	if err := json.Unmarshal(raw, &listed); err != nil {
		return "", failure.Classed(failure.VerifyMismatch, fmt.Errorf("the listing of %s: %w", want.Path, err))
	}
	files := dirtar.Sorted(listed.Files)
	for i, f := range files {
		if !dirtar.ValidPath(f.Path) || f.Size < 0 || (i > 0 && files[i-1].Path == f.Path) {
			return "", failure.Classed(failure.VerifyMismatch, fmt.Errorf("the listing of %s names %q, which is no file of a directory", want.Path, f.Path))
		}
	}
	if dirtar.Size(files) != want.Bytes || dirtar.ListingDigest(files) != want.Digest {
		return "", failure.Classed(failure.VerifyMismatch, fmt.Errorf("the listing of %s is not the point's record of it", want.Path))
	}
	// the listing as checked, not the bytes the server sent
	checked, err := json.Marshal(dirtar.Listing{Files: files})
	if err != nil {
		return "", err
	}
	name := ".yoink-listing-" + rand.Text() + ".json"
	if err := work.WriteFile(name, checked, listingMode); err != nil {
		return "", err
	}
	return name, nil
}
