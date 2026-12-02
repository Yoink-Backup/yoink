// Package strictjson reads single JSON documents with known fields.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Decode reads one JSON value and rejects unknown struct fields or trailing data.
func Decode(raw []byte, value any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if len(bytes.Trim(raw[d.InputOffset():], " \t\n\r")) != 0 {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}
