package archive

import (
	"fmt"
	"net/url"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/runtime"
)

// DownloadSubresource is the RecoveryPoint subresource that streams a point's files: GET
// .../recoverypoints/<name>/download?path=/point/<path>&offset=<n>&length=<n> reads a range of one file, without a path
// a range of the tar of all its files. Its own right, get recoverypoints/download, allows it: the right to read a
// point (get recoverypoints) lists its files but downloads none.
const DownloadSubresource = "download"

// FileRoot is where a point's files lie as its file list names them: /point/<path>.
const FileRoot = "/point/"

// PointDownloadOptions are a download's query: the file (as the point's file list names it, /point/<path>; empty for
// the tar of all files) and the range, which the archive API reads in one request of at most the broker's maximum.
// +k8s:openapi-gen=true
type PointDownloadOptions struct {
	metav1.TypeMeta `json:",inline"`
	Path            string `json:"path,omitempty"`
	Offset          int64  `json:"offset,omitempty"`
	Length          int64  `json:"length,omitempty"`
}

// DeepCopyObject copies the options.
func (o *PointDownloadOptions) DeepCopyObject() runtime.Object {
	out := *o
	return &out
}

// Query is the options as a download's URL query.
func (o PointDownloadOptions) Query() url.Values {
	q := url.Values{}
	if o.Path != "" {
		q.Set("path", o.Path)
	}
	if o.Offset != 0 {
		q.Set("offset", strconv.FormatInt(o.Offset, 10))
	}
	if o.Length != 0 {
		q.Set("length", strconv.FormatInt(o.Length, 10))
	}
	return q
}

// pointDownloadFromQuery reads the options from a download's query, the parameter codec's conversion.
func pointDownloadFromQuery(in *url.Values, out *PointDownloadOptions, _ conversion.Scope) error {
	for _, key := range []string{"path", "offset", "length"} {
		if len((*in)[key]) > 1 {
			return fmt.Errorf("download option %q may appear only once", key)
		}
	}
	*out = PointDownloadOptions{Path: in.Get("path")}
	for name, field := range map[string]*int64{"offset": &out.Offset, "length": &out.Length} {
		raw := in.Get(name)
		if raw == "" {
			continue
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("%s is no number of bytes of at least 0: %q", name, raw)
		}
		*field = n
	}
	return nil
}
