package repository

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Header is how every part begins: an age file's first line.
const Header = "age-encryption.org/v1\n"

// MasterBytes is the least a cluster's restore master holds.
const MasterBytes = 32

// ParseRecipients reads age recipients (age1…).
func ParseRecipients(ss []string) ([]age.Recipient, error) {
	out := make([]age.Recipient, 0, len(ss))
	for _, s := range ss {
		r, err := age.ParseX25519Recipient(strings.TrimSpace(s))
		if err != nil {
			return nil, fmt.Errorf("recipient %q: %w", s, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// sealedSize bounds an age file of plain bytes to recipients: its header (a stanza per recipient, the MAC), the
// payload's nonce and a 16-byte tag per 64 KiB chunk.
func sealedSize(plain, recipients int) int {
	const chunk, tag, nonce, header, stanza = 64 << 10, 16, 16, 256, 256
	return header + stanza*recipients + nonce + plain + (plain/chunk+1)*tag
}

// Seal encrypts one part to every recipient into a buffer sized once (sealedSize): a part is up to 32 MiB, and a buffer
// that grew by doubling left as much garbage again beside it.
func Seal(plain []byte, recipients []age.Recipient) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(sealedSize(len(plain), len(recipients)))
	w, err := age.Encrypt(&out, recipients...)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Open decrypts one part with whichever identity it was encrypted to, into one buffer of the plaintext's size, which
// age authenticates with the payload's last chunk before anything is decrypted into it: a restore opens every chunk it
// serves, and a buffer that grew by doubling allocated and cleared the plaintext about three times.
func Open(sealed []byte, identities ...age.Identity) ([]byte, error) {
	r, size, err := age.DecryptReaderAt(bytes.NewReader(sealed), int64(len(sealed)), identities...)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, size)
	if n, err := r.ReadAt(plain, 0); n != len(plain) || (err != nil && !errors.Is(err, io.EOF)) {
		return nil, fmt.Errorf("decrypt: %d of %d bytes: %w", n, len(plain), err)
	}
	return plain, nil
}

// NamespaceIdentity is the key of one namespace's backups in a cluster: derived from the cluster's restore master with
// HKDF-SHA-256 over the cluster and the namespace, stored nowhere. The broker derives it for a restore test of that
// namespace; whoever holds the master derives every namespace's key of its cluster.
func NamespaceIdentity(master []byte, cluster, namespace string) (*age.X25519Identity, error) {
	if len(master) < MasterBytes {
		return nil, fmt.Errorf("the restore master holds %d bytes, fewer than %d", len(master), MasterBytes)
	}
	return DerivedIdentity(master, string(namespaceKeySalt), cluster+"/"+namespace)
}

// namespaceKeySalt is the HKDF salt of every namespace key, fixed since the first release: other bytes would derive
// other keys, and no backup made before could be read (TestANamespaceKeyIsStableAndDiffersPerNamespaceAndCluster pins
// them). The bytes are kept masked (each XOR saltMask) and unmasked at start, so the salt's text, an earlier name of the
// program, appears neither in the source nor in the binary.
var namespaceKeySalt = unmask([]byte{
	0xc1, 0x91, 0xd6, 0x88, 0xc7, 0xc4, 0xc6, 0xce, 0xd0, 0xd5, 0x85, 0xcb, 0xc4, 0xc8,
	0xc0, 0xd6, 0xd5, 0xc4, 0xc6, 0xc0, 0x85, 0xce, 0xc0, 0xdc, 0x85, 0xd3, 0x94,
})

// saltMask is the byte namespaceKeySalt's bytes are masked with.
const saltMask = 0xa5

// unmask returns the bytes of masked, each XOR saltMask.
func unmask(masked []byte) []byte {
	out := make([]byte, len(masked))
	for i, b := range masked {
		out[i] = b ^ saltMask
	}
	return out
}

// DerivedIdentity is the age identity HKDF-SHA-256 derives from a secret, a salt naming its use and info: one secret
// that the hosting generates and keeps gives a key that every holder derives alike and none stores.
func DerivedIdentity(secret []byte, salt, info string) (*age.X25519Identity, error) {
	key, err := hkdf.Key(sha256.New, secret, []byte(salt), info, 32)
	if err != nil {
		return nil, err
	}
	return age.ParseX25519Identity(strings.ToUpper(bech32("age-secret-key-", key)))
}

// ReadIdentity reads an age identity (AGE-SECRET-KEY-1…) as it comes from the operator's escrow, typed, piped or in a file: the
// first line that is no comment.
func ReadIdentity(text string) (*age.X25519Identity, error) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return age.ParseX25519Identity(strings.ToUpper(line))
	}
	return nil, errors.New("no age identity (AGE-SECRET-KEY-1…) was given")
}

// OpenStored checks a chunk's stored copy, sealed, against the size and SHA-256 the index records of its one part and
// only then decrypts it, and checks the plaintext, the compressed bytes, against the chunk's stored size. The SHA-256
// of the sealed bytes fixes the plaintext: age authenticates every payload chunk (ChaCha20-Poly1305) under the file
// key that the checked header holds, so other plaintext never decrypts from them, and the chunk's stored SHA-256,
// which its seal took of the bytes it encrypted, would only hash the same bytes again. Decompress checks the chunk's
// own size and SHA-256 after it.
func OpenStored(sealed []byte, c Chunk, identities ...age.Identity) ([]byte, error) {
	if len(c.Parts) != 1 || int64(len(sealed)) != c.Parts[0].Size || store.Checksum(sealed) != c.Parts[0].SHA256 {
		return nil, errors.New("a stored chunk is not as indexed")
	}
	plain, err := Open(sealed, identities...)
	if err != nil {
		return nil, err
	}
	if int64(len(plain)) != c.StoredSize {
		return nil, errors.New("a stored chunk does not match its stored size")
	}
	return plain, nil
}

// Getter reads one object of a backup's directory by its name in it (a part or the manifest).
type Getter func(ctx context.Context, name string) ([]byte, error)

// BucketGetter reads a backup's objects from a store.
func BucketGetter(s store.Store, b Backup) Getter {
	return func(ctx context.Context, name string) ([]byte, error) {
		return s.Get(ctx, b.Dir+name, "", "", PartSize+1<<20)
	}
}

// Fetch writes a backup's plaintext to w: each part is read, checked against the manifest's size and SHA-256, decrypted
// and written in order, and the whole is checked against the plaintext's size and SHA-256 at the end. Nothing of a part
// that fails a check reaches w.
func Fetch(ctx context.Context, get Getter, m *Manifest, w io.Writer, identities ...age.Identity) error {
	whole := sha256.New()
	var size int64
	for _, p := range m.Payload.Parts {
		sealed, err := get(ctx, p.Name)
		if err != nil {
			return fmt.Errorf("fetch %s: %w", p.Name, err)
		}
		if int64(len(sealed)) != p.Size || store.Checksum(sealed) != p.SHA256 {
			return fmt.Errorf("%s does not match its size and SHA-256 in the manifest", p.Name)
		}
		if !bytes.HasPrefix(sealed, []byte(Header)) {
			return fmt.Errorf("%s is no age file", p.Name)
		}
		plain, err := Open(sealed, identities...)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", p.Name, err)
		}
		whole.Write(plain)
		size += int64(len(plain))
		if _, err := w.Write(plain); err != nil {
			return err
		}
	}
	if size != m.Payload.Size || base64.StdEncoding.EncodeToString(whole.Sum(nil)) != m.Payload.SHA256 {
		return errors.New("the restored payload does not match its size and SHA-256 in the manifest")
	}
	return nil
}

// Fingerprint is a short name of a recipient for logs and listings.
func Fingerprint(recipient string) string {
	sum := sha256.Sum256([]byte(recipient))
	return hex.EncodeToString(sum[:4])
}

// bech32 encodes data with BIP-173's checksum, as age writes its keys.
func bech32(hrp string, data []byte) string {
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	values := convertBits(data)
	checksum := bech32Checksum(hrp, values)
	var b strings.Builder
	b.WriteString(hrp + "1")
	for _, v := range append(values, checksum...) {
		b.WriteByte(charset[v])
	}
	return b.String()
}

func convertBits(data []byte) []byte {
	var out []byte
	acc, bits := uint32(0), uint(0)
	for _, d := range data {
		acc = acc<<8 | uint32(d)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out = append(out, byte(acc>>bits&31))
		}
	}
	if bits > 0 {
		out = append(out, byte(acc<<(5-bits)&31))
	}
	return out
}

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if top>>uint(i)&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

func bech32Checksum(hrp string, values []byte) []byte {
	var expanded []byte
	for i := 0; i < len(hrp); i++ {
		expanded = append(expanded, hrp[i]>>5)
	}
	expanded = append(expanded, 0)
	for i := 0; i < len(hrp); i++ {
		expanded = append(expanded, hrp[i]&31)
	}
	mod := bech32Polymod(append(append(expanded, values...), 0, 0, 0, 0, 0, 0)) ^ 1
	out := make([]byte, 6)
	for i := range out {
		out[i] = byte(mod >> uint(5*(5-i)) & 31)
	}
	return out
}
