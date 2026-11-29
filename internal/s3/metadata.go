package s3

import (
	"net/http"
	"slices"
	"strings"
)

// An object's metadata is what S3 keeps of it besides its bytes and that a copy of it keeps: its content headers and
// the user metadata its writer gave it (x-amz-meta-*). A copy written with these headers reads back as the original
// does.

// contentHeaders are the content headers of an object that a copy keeps.
var contentHeaders = []string{"cache-control", "content-disposition", "content-encoding", "content-language", "content-type", "expires"}

// userMetadataPrefix starts the name of each of an object's user metadata headers.
const userMetadataPrefix = "x-amz-meta-"

// Metadata is an object's metadata among its response headers, by lower-case header name; nil when it has none.
func Metadata(h http.Header) map[string]string {
	var out map[string]string
	for name, values := range h {
		lower := strings.ToLower(name)
		if len(values) == 0 || !IsMetadataHeader(lower) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[lower] = strings.Join(values, ",")
	}
	return out
}

// IsMetadataHeader says whether a lower-case header name is one of an object's metadata.
func IsMetadataHeader(lower string) bool {
	return strings.HasPrefix(lower, userMetadataPrefix) || slices.Contains(contentHeaders, lower)
}
