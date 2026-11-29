package offline

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

func decodeSignedJSON(raw []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func readSignedJSONFile(path string, size int64, digest string, value any) error {
	const maxSize = 32 << 20
	if size <= 0 || size > maxSize || !kitDigest.MatchString(digest) {
		return errors.New("invalid signed file size or SHA-256")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != size {
		return errors.New("file differs from the signed size or file type")
	}
	raw, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) != size || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != digest {
		return errors.New("file differs from signed digest")
	}
	return decodeSignedJSON(raw, value)
}
