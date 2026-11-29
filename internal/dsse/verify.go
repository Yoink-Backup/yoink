// Package dsse verifies signed recovery metadata with an explicit expected payload type.
package dsse

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
)

type envelope struct {
	PayloadType string `json:"payloadType"`
	Payload     string `json:"payload"`
	Signatures  []struct {
		Sig string `json:"sig"`
	} `json:"signatures"`
}

func smallFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("metadata exceeds size limit")
	}
	return data, nil
}

func publicKey(path string) (ed25519.PublicKey, error) {
	b, err := smallFile(path, 16<<10)
	if err != nil {
		return nil, err
	}
	block, rest := pem.Decode(b)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected a PEM public key")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := k.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("expected an Ed25519 public key")
	}
	return key, nil
}

func decode64(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.Strict().DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("invalid base64")
}

// Read authenticates an envelope of the caller's expected purpose against independent PEM keys.
func Read(path, purpose string, keyFiles []string) ([]byte, error) {
	keys, err := TrustKeys(keyFiles)
	if err != nil {
		return nil, err
	}
	return ReadWithKeys(path, purpose, keys)
}

// TrustKeys loads the full supplied Ed25519 key ring, including rotation keys.
func TrustKeys(keyFiles []string) ([]ed25519.PublicKey, error) {
	if len(keyFiles) == 0 || len(keyFiles) > 32 {
		return nil, errors.New("supply between one and 32 independent trust keys")
	}
	keys := make([]ed25519.PublicKey, 0, len(keyFiles))
	for _, file := range keyFiles {
		k, err := publicKey(file)
		if err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, nil
}

// ReadWithKeys authenticates a signed payload with the caller's in-memory trust ring.
func ReadWithKeys(path, purpose string, keys []ed25519.PublicKey) ([]byte, error) {
	raw, err := smallFile(path, 64<<10)
	if err != nil {
		return nil, err
	}
	var env envelope
	if err = json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if env.PayloadType != purpose {
		return nil, errors.New("unexpected signed payload purpose")
	}
	if len(env.Signatures) == 0 || len(env.Signatures) > 32 {
		return nil, errors.New("invalid envelope signature count")
	}
	payload, err := decode64(env.Payload)
	if err != nil {
		return nil, err
	}
	// DSSE pre-authentication encoding signs the purpose and the exact payload bytes.
	msg := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(purpose), purpose, len(payload))
	msg = append(msg, payload...)
	for _, s := range env.Signatures {
		sig, err := decode64(s.Sig)
		if err != nil || len(sig) != ed25519.SignatureSize {
			continue
		}
		for _, k := range keys {
			if ed25519.Verify(k, msg, sig) {
				return payload, nil
			}
		}
	}
	return nil, errors.New("no trusted signature")
}
