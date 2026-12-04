package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// RestoreLocalObjects materializes checked offline files into a replay's own bucket.
// It uses the same conditional writes and object metadata as an in-cluster restore.
func RestoreLocalObjects(ctx context.Context, target BucketSource, dir string, objects []repository.BucketObject, selected []bool) error {
	if len(objects) != len(selected) {
		return errors.New("selection and index differ in length")
	}
	numbered, err := repository.NeedsNumberedPaths(objects)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	dst := target.client()
	if err := dst.CreateBucket(ctx, target.Bucket); err != nil {
		return store.Keyless(err)
	}
	for i, obj := range objects {
		if obj.Size < 0 {
			return fmt.Errorf("object %d has a negative size", i)
		}
		file, marker := repository.IndexedObjectPath(obj, i, numbered)
		read := func(each func(int, []byte) error) error { return readLocalParts(ctx, root, file, marker, obj, each) }
		if selected[i] {
			parts := int(obj.Size / repository.PartSize)
			if obj.Size%repository.PartSize != 0 {
				parts++
			}
			err = putObjectParts(ctx, dst, target.Bucket, obj, true, parts, read)
			if err == nil {
				err = readBack(ctx, dst, target.Bucket, obj)
			}
		} else {
			err = read(func(int, []byte) error { return nil })
		}
		if err != nil {
			return fmt.Errorf("object %d: %w", i, pathless(err))
		}
	}
	return nil
}

func readLocalParts(ctx context.Context, root *os.Root, name string, marker bool, obj repository.BucketObject, each func(int, []byte) error) error {
	info, err := root.Stat(name)
	if err != nil {
		return err
	}
	var reader io.Reader = strings.NewReader("")
	if marker {
		if !info.IsDir() {
			return errors.New("missing directory marker")
		}
	} else {
		if !info.Mode().IsRegular() || info.Size() != obj.Size {
			return errors.New("offline file differs from its index")
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		reader = f
	}
	hash := sha256.New()
	remaining := obj.Size
	buf := make([]byte, min(remaining, repository.PartSize))
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := buf[:min(remaining, int64(len(buf)))]
		if _, err := io.ReadFull(reader, part); err != nil {
			return err
		}
		hash.Write(part)
		remaining -= int64(len(part))
		if remaining == 0 && hex.EncodeToString(hash.Sum(nil)) != obj.SHA256 {
			return errors.New("offline file differs from its indexed SHA-256")
		}
		if err := each(i, part); err != nil {
			return err
		}
		if remaining == 0 {
			return nil
		}
	}
}
