package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// A point's files download through the archive API's subresource recoverypoints/download with the person's own token:
// the API server allows it only to who holds that right in the point's namespace, and the broker behind it decrypts
// and records the download. The console holds no key and keeps nothing: it streams each range on as it arrives.

// downloadRange is the most the console asks the archive API for at once, half the broker's maximum, so that every
// request ends well within the API server's request timeout.
const downloadRange = 32 << 20

// mcpReadLimit is the most an MCP tool reads of a file at once.
const mcpReadLimit = 1 << 20

// downloadRight is the right a download needs, in kubectl auth can-i's words, by which web.rightHolders names its group.
var downloadRight = "get " + archive.RecoveryPointResource + "/" + archive.DownloadSubresource + "." + archive.Group

// downloadRefused is the API server's answer to a download it did not serve: its status and message.
type downloadRefused struct {
	code    int
	message string
}

func (e *downloadRefused) Error() string { return e.message }

// pointFiles reads points' files through the cluster's archive API with a caller's token.
type pointFiles struct {
	cfg    *rest.Config
	client func(token string) *http.Client
}

// read asks for one range of a point's file, or of the tar of all its files (no path), and returns the answer to stream.
func (f pointFiles) read(ctx context.Context, token, namespace, dataSet, run string, o archive.PointDownloadOptions) (*http.Response, error) {
	u := strings.TrimSuffix(f.cfg.Host, "/") + "/apis/" + archive.Group + "/" + archive.Version + "/namespaces/" + url.PathEscape(namespace) +
		"/" + archive.RecoveryPointResource + "/" + url.PathEscape(archive.PointName(dataSet, run)) + "/" + archive.DownloadSubresource
	if q := o.Query().Encode(); q != "" {
		u += "?" + q
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", f.cfg.UserAgent)
	resp, err := f.client(token).Do(req)
	if err != nil {
		return nil, &downloadRefused{http.StatusBadGateway, "The archive API does not answer, so the point's files cannot be downloaded now."}
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var status metav1.Status
	message := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &status) == nil && status.Message != "" {
		message = status.Message
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return nil, &downloadRefused{resp.StatusCode, message}
}

// mayDownload asks the cluster whether the person may download the point, and names the right and its group when not.
func mayDownload(ctx context.Context, core kubernetes.Interface, holders RightHolders, namespace, point string) (bool, string) {
	if mayAccess(ctx, core, authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "get", Group: archive.Group,
		Resource: archive.RecoveryPointResource, Subresource: archive.DownloadSubresource, Name: point}) {
		return true, ""
	}
	why := "Downloading this point's files needs the right get " + archive.RecoveryPointResource + "/" + archive.DownloadSubresource +
		" in namespace " + namespace
	if group := holders[downloadRight]; group != "" {
		return false, why + ", which the group " + group + " holds."
	}
	return false, why + ", which you do not hold; reading a point does not include it."
}

// servePointDownload streams a point's file (?path=/point/<path>) or the tar of all its files: GET
// .../datasets/<name>/points/<run>/download below its cluster.
func servePointDownload(files pointFiles) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		namespace, name, run := r.PathValue("namespace"), r.PathValue("name"), r.PathValue("run")
		query, err := url.ParseQuery(r.URL.RawQuery)
		file := query.Get("path")
		if _, runErr := repository.RunTime(run); err != nil || runErr != nil || !onlyOnce(query, "path") || !statusview.ValidNamespace(namespace) ||
			len(validation.IsDNS1123Subdomain(name)) != 0 || (file != "" && !strings.HasPrefix(file, archive.FileRoot)) {
			writeError(w, http.StatusBadRequest)
			return
		}
		read := func(offset, length int64) (*http.Response, error) {
			return files.read(r.Context(), token, namespace, name, run, archive.PointDownloadOptions{Path: file, Offset: offset, Length: length})
		}
		header := r.Header.Get("Range")
		probe := file != "" && header != "" && r.Method == http.MethodGet
		length := int64(downloadRange)
		if probe || r.Method == http.MethodHead {
			length = 1 // Learn the file size and digest through the authorized download.
		}
		first, err := read(0, length)
		if err != nil {
			writeDownloadError(w, err)
			return
		}
		size, err := strconv.ParseInt(first.Header.Get("Yoink-Size"), 10, 64)
		if err != nil || size < 0 {
			first.Body.Close()
			writeError(w, http.StatusBadGateway)
			return
		}
		filename, kind := path.Base(file), "application/octet-stream"
		if file == "" {
			filename, kind = name+"-"+run+".tar", "application/x-tar"
		}
		digest := first.Header.Get("Yoink-Digest")
		start, end, status := int64(0), size, http.StatusOK
		if file != "" && fileDigest.MatchString(digest) {
			tag := strconv.Quote(digest)
			w.Header().Set("ETag", tag)
			w.Header().Set("Accept-Ranges", "bytes")
			if validator := r.Header.Get("If-Range"); probe && (validator == "" || validator == tag) {
				start, end, status = downloadSpan(header, size)
			}
		}
		if status == http.StatusRequestedRangeNotSatisfiable {
			first.Body.Close()
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			writeError(w, status)
			return
		}
		next := func(offset int64) (*http.Response, error) {
			resp, err := read(offset, min(downloadRange, end-offset))
			if err != nil {
				return nil, err
			}
			rangeSize, err := strconv.ParseInt(resp.Header.Get("Yoink-Size"), 10, 64)
			if err != nil || rangeSize != size || resp.Header.Get("Yoink-Digest") != digest {
				resp.Body.Close()
				return nil, errors.New("the archive API changed the download size or digest between ranges")
			}
			return resp, nil
		}
		if start > 0 {
			first.Body.Close()
			first, err = next(start)
			if err != nil {
				writeDownloadError(w, err)
				return
			}
		}
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
		if r.Method == http.MethodHead {
			first.Body.Close()
			return
		}
		if status == http.StatusPartialContent {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, size))
			w.WriteHeader(status)
		}
		wholeDigest := digest
		if start != 0 || end != size {
			wholeDigest = "" // The repository verifies the chunks. A whole-file hash requires every byte.
		}
		if err := streamRanges(w, first, start, end, wholeDigest, next); err != nil {
			// the answer's length tells the browser that the download ended early
			panic(http.ErrAbortHandler)
		}
	}
}

// writeDownloadError reports an archive read failure before the attachment starts.
func writeDownloadError(w http.ResponseWriter, err error) {
	w.Header().Del("ETag")
	w.Header().Del("Accept-Ranges")
	var refused *downloadRefused
	if errors.As(err, &refused) {
		http.Error(w, refused.message, refused.code)
		return
	}
	writeError(w, http.StatusBadGateway)
}

// digestWriter forwards a file as it is hashed. It verifies the digest before sending the write that would
// complete the client's Content-Length, so a mismatch is visible even if earlier bytes are already on the wire.
type digestWriter struct {
	out       io.Writer
	whole     hash.Hash
	want      string
	remaining int64
}

// Write forwards p only if a completed file matches its expected digest.
func (d *digestWriter) Write(p []byte) (int, error) {
	_, _ = d.whole.Write(p)
	d.remaining -= int64(len(p))
	if d.remaining == 0 && fmt.Sprintf("sha256:%x", d.whole.Sum(nil)) != d.want {
		return 0, errors.New("the download does not match the file's SHA-256")
	}
	return d.out.Write(p)
}

var fileDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var singleRange = regexp.MustCompile(`(?i)^bytes=([0-9]*)-([0-9]*)$`)

// downloadSpan returns the half-open interval for a single byte range. Unsupported
// range sets and malformed ranges receive the ordinary complete representation.
func downloadSpan(header string, size int64) (start, end int64, status int) {
	m := singleRange.FindStringSubmatch(header)
	if m == nil || m[1] == "" && m[2] == "" {
		return 0, size, http.StatusOK
	}
	// The regexp accepts only decimal digits. ParseInt saturates overflow at MaxInt64.
	if m[1] == "" {
		suffix, _ := strconv.ParseInt(m[2], 10, 64)
		start = size - min(suffix, size)
	} else {
		start, _ = strconv.ParseInt(m[1], 10, 64)
	}
	end = size
	if m[1] != "" && m[2] != "" {
		last, _ := strconv.ParseInt(m[2], 10, 64)
		if last < start {
			return 0, size, http.StatusOK
		}
		end = min(last, size-1) + 1
	}
	if start >= end {
		return 0, 0, http.StatusRequestedRangeNotSatisfiable
	}
	return start, end, http.StatusPartialContent
}

// streamRanges streams [offset,end), checking the whole-file digest when supplied.
func streamRanges(w io.Writer, first *http.Response, offset, end int64, digest string, next func(offset int64) (*http.Response, error)) error {
	if digest != "" {
		w = &digestWriter{out: w, whole: sha256.New(), want: digest, remaining: end - offset}
		if end == offset {
			first.Body.Close()
			_, err := w.Write(nil)
			return err
		}
	}
	resp := first
	for {
		n, err := io.Copy(w, io.LimitReader(resp.Body, end-offset))
		resp.Body.Close()
		if err != nil {
			return err
		}
		offset += n
		if offset >= end {
			break
		}
		if n == 0 {
			return fmt.Errorf("the archive API answered no byte at %d of %d", offset, end)
		}
		if resp, err = next(offset); err != nil {
			return err
		}
	}
	return nil
}

// mcpPoints are the MCP server's tools of points' files, which read with the caller's token as the console does.
type mcpPoints struct {
	files   pointFiles
	clients func(token string) (kubernetes.Interface, dynamic.Interface, error)
	cluster string
}

// mcpPointTools are the tools' definitions.
func mcpPointTools() []mcpObject {
	point := mcpObject{
		"namespace": mcpObject{"type": "string"}, "dataSet": mcpObject{"type": "string"},
		"run": mcpObject{"type": "string", "description": "The point's run, as backup_status and the console name it (20261202t210139z)."},
	}
	read := mcpObject{"path": mcpObject{"type": "string", "description": "The file as list_point_files names it (/point/<path>)."},
		"offset": mcpObject{"type": "integer", "minimum": 0, "description": "The first byte to read."},
		"length": mcpObject{"type": "integer", "minimum": 1, "maximum": mcpReadLimit, "description": "How many bytes to read, at most " + strconv.Itoa(mcpReadLimit) + " (the default)."}}
	for k, v := range point {
		read[k] = v
	}
	return []mcpObject{
		{"name": "list_point_files", "description": "List a recovery point's files with their sizes and SHA-256, and whether the caller may download them (get recoverypoints/download in the namespace).",
			"inputSchema": mcpObject{"type": "object", "required": []string{"namespace", "dataSet", "run"}, "additionalProperties": false, "properties": point},
			"annotations": mcpObject{"readOnlyHint": true}},
		{"name": "read_point_file", "description": "Read a range of a recovery point's file with the caller's Kubernetes identity, which needs get recoverypoints/download in the namespace; every read is recorded on the data set. Text comes back as text, other bytes as a base64 blob.",
			"inputSchema": mcpObject{"type": "object", "required": []string{"namespace", "dataSet", "run", "path"}, "additionalProperties": false, "properties": read},
			"annotations": mcpObject{"readOnlyHint": true}},
	}
}

// call runs a tool of points' files: its result, or the JSON-RPC error of invalid arguments.
func (m *mcpPoints) call(ctx context.Context, token, name string, raw map[string]json.RawMessage) (result, rpcError mcpObject) {
	var args struct {
		Namespace, DataSet, Run, Path string
		Offset, Length                int64
	}
	args.Length = mcpReadLimit
	fields := map[string]any{"namespace": &args.Namespace, "dataSet": &args.DataSet, "run": &args.Run}
	if name == "read_point_file" {
		fields["path"], fields["offset"], fields["length"] = &args.Path, &args.Offset, &args.Length
	}
	for key, value := range raw {
		field, ok := fields[key]
		if !ok {
			return nil, mcpObject{"code": -32602, "message": fmt.Sprintf("%s has no argument %q", name, key)}
		}
		if string(value) == "null" || json.Unmarshal(value, field) != nil {
			return nil, mcpObject{"code": -32602, "message": fmt.Sprintf("Invalid value for %s", key)}
		}
	}
	_, runErr := repository.RunTime(args.Run)
	if !statusview.ValidNamespace(args.Namespace) || len(validation.IsDNS1123Subdomain(args.DataSet)) != 0 || runErr != nil {
		return nil, mcpObject{"code": -32602, "message": "Expected a namespace, a data set and a run (20261202t210139z)"}
	}
	failed := func(message string) mcpObject {
		return mcpObject{"isError": true, "content": []mcpObject{{"type": "text", "text": message}}}
	}
	if name == "list_point_files" {
		core, dyn, err := m.clients(token)
		if err != nil {
			return failed("The point could not be read with the caller's Kubernetes identity."), nil
		}
		point, err := statusview.ReadRecoveryPoint(ctx, dyn, args.Namespace, archive.PointName(args.DataSet, args.Run))
		if err != nil {
			return failed("The point could not be read with the caller's Kubernetes identity: " + err.Error()), nil
		}
		may, why := mayDownload(ctx, core, nil, args.Namespace, point.Name)
		out := mcpObject{"cluster": m.cluster, "namespace": args.Namespace, "dataSet": args.DataSet, "run": args.Run, "id": point.Spec.ID,
			"files": point.Files, "mayDownload": may}
		if !may {
			out["whyNot"] = why
		}
		text, _ := json.Marshal(out)
		return mcpObject{"structuredContent": out, "content": []mcpObject{{"type": "text", "text": string(text)}}}, nil
	}
	length := args.Length
	if !strings.HasPrefix(args.Path, archive.FileRoot) || args.Offset < 0 || length < 1 || length > mcpReadLimit {
		return nil, mcpObject{"code": -32602, "message": fmt.Sprintf("Expected a path /point/<path>, an offset of at least 0 and a length of at least 1 and at most %d bytes", mcpReadLimit)}
	}
	resp, err := m.files.read(ctx, token, args.Namespace, args.DataSet, args.Run, archive.PointDownloadOptions{Path: args.Path, Offset: args.Offset, Length: length})
	if err != nil {
		return failed(err.Error()), nil
	}
	defer resp.Body.Close()
	size, err := strconv.ParseInt(resp.Header.Get("Yoink-Size"), 10, 64)
	if err != nil || size < 0 {
		return failed("The archive API returned an invalid file size."), nil
	}
	remaining := max(size-args.Offset, 0)
	limit := min(length, remaining)
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || (len(data) == 0 && remaining > 0) {
		return failed("The archive API's answer ended early."), nil
	}
	if int64(len(data)) > limit {
		return failed("The archive API returned bytes outside the file range."), nil
	}
	out := mcpObject{"path": args.Path, "offset": args.Offset, "bytes": len(data), "size": size, "sha256": resp.Header.Get("Yoink-Digest"),
		"complete": int64(len(data)) == remaining}
	content := mcpObject{"type": "text", "text": string(data)}
	if !utf8.Valid(data) {
		content = mcpObject{"type": "resource", "resource": mcpObject{
			"uri":      "yoink://" + m.cluster + "/namespaces/" + args.Namespace + "/recoverypoints/" + archive.PointName(args.DataSet, args.Run) + args.Path,
			"mimeType": "application/octet-stream", "blob": base64.StdEncoding.EncodeToString(data)}}
	}
	return mcpObject{"structuredContent": out, "content": []mcpObject{content}}, nil
}
