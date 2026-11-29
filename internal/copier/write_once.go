package copier

import (
	"context"
	"crypto/md5" //nolint:gosec // the ETag of a single PUT is its body's MD5, which the copier compares, never trusts for integrity alone
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/s3"
)

// putOnce writes an object under its key unless the key holds it already. Every write sends If-None-Match: *, so it
// never replaces a version; a 412 means an earlier write, such as one of a pass that ended at its deadline, took the
// key. The copier holds no read right on the stores it writes, so it checks that object in the bucket's listing: of the
// body's size and with the body's MD5 as its ETag (a single PUT's), it counts as written and present is true; anything
// else fails with both sizes and checksums, never silently.
func putOnce(ctx context.Context, c *s3.Client, bucket, key string, body []byte) (present bool, err error) {
	err = c.Put(ctx, bucket, key, body, map[string]string{s3.HeaderChecksum: s3.Checksum(body), "If-None-Match": "*"})
	if s3.StatusOf(err) != http.StatusPreconditionFailed {
		return false, err
	}
	listed, err := c.List(ctx, bucket, key)
	if err != nil {
		return false, fmt.Errorf("%s exists already, and listing it failed: %w", key, err)
	}
	sum := md5.Sum(body) //nolint:gosec // see the import
	want := hex.EncodeToString(sum[:])
	for _, o := range listed {
		if o.Key != key {
			continue
		}
		if got := strings.Trim(o.ETag, `"`); o.Size == int64(len(body)) && strings.EqualFold(got, want) {
			return true, nil
		}
		return false, &takenError{fmt.Sprintf("%s exists already with other bytes: it holds %d bytes of ETag %s, this write %d bytes of md5 %s and sha256 %s",
			key, o.Size, o.ETag, len(body), want, s3.Checksum(body))}
	}
	return false, fmt.Errorf("%s exists already (412), but its bucket does not list it yet", key)
}

// takenError is a write whose key holds other bytes already.
type takenError struct{ message string }

func (e *takenError) Error() string { return e.message }
