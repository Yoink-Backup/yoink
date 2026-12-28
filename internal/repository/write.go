package repository

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Uploader stores one object of a backup's directory under its name (a part or the manifest), with its checksum, and
// must never overwrite one.
type Uploader func(ctx context.Context, name string, body []byte) error

// Write reads the plaintext from r in parts of at most partSize bytes, encrypts each to every recipient and uploads it,
// and returns the payload's description for the manifest. An empty plaintext still makes one part, so a backup always has
// one.
func Write(ctx context.Context, r io.Reader, recipients []age.Recipient, upload Uploader, partSize int, format string) (Payload, error) {
	if len(recipients) == 0 {
		return Payload{}, errors.New("no recipient: a backup is never stored unencrypted")
	}
	p := Payload{Format: format}
	whole := sha256.New()
	buf := make([]byte, partSize)
	for n := 0; ; n++ {
		read, err := io.ReadFull(r, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return Payload{}, err
		}
		if read == 0 && n > 0 {
			break
		}
		plain := buf[:read]
		whole.Write(plain)
		p.Size += int64(read)
		sealed, sealErr := Seal(plain, recipients)
		if sealErr != nil {
			return Payload{}, sealErr
		}
		name := PartName(n)
		if upErr := upload(ctx, name, sealed); upErr != nil {
			return Payload{}, upErr
		}
		p.Parts = append(p.Parts, Part{Name: name, Size: int64(len(sealed)), SHA256: store.Checksum(sealed)})
		if read < partSize {
			break
		}
	}
	p.SHA256 = base64.StdEncoding.EncodeToString(whole.Sum(nil))
	return p, nil
}

// Commit validates the manifest and uploads it, the last object of a backup: from now on the backup counts.
func Commit(ctx context.Context, m *Manifest, upload Uploader) error {
	m.Format = Format
	if err := m.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	return upload(ctx, ManifestName, data)
}

// skipped takes a JSON value and keeps nothing of it.
type skipped struct{}

func (*skipped) UnmarshalJSON([]byte) error { return nil }

// ReadManifestHeader is ReadManifest without the references: References and ReferencePartCounts stay empty, so it holds
// nothing that grows with the objects a point references, and it checks neither. Only for a caller that neither grants
// nor decides anything from them and hands the manifest on to a reader that checks it whole.
func ReadManifestHeader(data []byte) (*Manifest, error) {
	var j struct {
		manifestJSON
		References          skipped `json:"references"`
		ReferencePartCounts skipped `json:"referencePartCounts"`
	}
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, err
	}
	m := j.manifest()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// ReadManifest parses and validates a manifest.
func ReadManifest(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}
