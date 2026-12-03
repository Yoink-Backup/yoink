package coordinator

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
)

// packJSON compresses a journal ConfigMap's JSON entry.
func packJSON(raw []byte) ([]byte, error) {
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return packed.Bytes(), nil
}

// unpackJSON reads a journal entry. An absent key leaves the destination at its initial value.
func unpackJSON(raw []byte, into any) error {
	if len(raw) == 0 {
		return nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer zr.Close()
	return json.NewDecoder(zr).Decode(into)
}
