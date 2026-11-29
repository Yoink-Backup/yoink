package s3

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Verify checks a request's Signature store.Version 4, in its Authorization header or its query, against the secrets of the
// access keys it knows, as object storage does, and returns the access key that signed it and the lower-case names of the
// headers the signature covers. The local stand-in of object storage (internal/s3/s3test) uses it; nothing in the program
// accepts requests signed for object storage.
func Verify(r *http.Request, region string, secrets map[string]string, now time.Time) (string, []string, error) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		return verifyHeader(r, region, secrets, auth)
	}
	return verifyQuery(r, region, secrets, now)
}

func verifyHeader(r *http.Request, region string, secrets map[string]string, auth string) (string, []string, error) {
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, algorithm+" "), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[2] != region {
		return "", nil, errors.New("credential of another region or malformed")
	}
	secret, ok := secrets[cred[0]]
	if !ok {
		return "", nil, errors.New("unknown access key")
	}
	names := strings.Split(fields["SignedHeaders"], ";")
	when, err := time.Parse(timeFormat, r.Header.Get("x-amz-date"))
	if err != nil {
		return "", nil, errors.New("no x-amz-date")
	}
	headers := map[string]string{}
	for _, name := range names {
		if name == "host" {
			headers[name] = r.Host
			continue
		}
		headers[name] = r.Header.Get(name)
	}
	query := map[string]string{}
	for k, vs := range r.URL.Query() {
		query[k] = vs[0]
	}
	want, _ := sign(store.Credentials{AccessKey: cred[0], SecretKey: secret}, region, r.Method, r.URL.Path, query, headers, r.Header.Get("x-amz-content-sha256"), when)
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return "", nil, errors.New("signature does not match")
	}
	return cred[0], names, nil
}

func verifyQuery(r *http.Request, region string, secrets map[string]string, now time.Time) (string, []string, error) {
	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") != algorithm {
		return "", nil, errors.New("anonymous request")
	}
	cred := strings.Split(q.Get("X-Amz-Credential"), "/")
	if len(cred) != 5 || cred[2] != region {
		return "", nil, errors.New("credential of another region or malformed")
	}
	secret, ok := secrets[cred[0]]
	if !ok {
		return "", nil, errors.New("unknown access key")
	}
	when, err := time.Parse(timeFormat, q.Get("X-Amz-Date"))
	if err != nil {
		return "", nil, errors.New("no X-Amz-Date")
	}
	seconds, err := strconv.Atoi(q.Get("X-Amz-Expires"))
	if err != nil || now.After(when.Add(time.Duration(seconds)*time.Second)) {
		return "", nil, errors.New("request has expired")
	}
	names := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	headers := map[string]string{}
	for _, name := range names {
		if name == "host" {
			headers[name] = r.Host
			continue
		}
		headers[name] = r.Header.Get(name)
	}
	query := map[string]string{}
	for k, vs := range q {
		if k != "X-Amz-Signature" {
			query[k] = vs[0]
		}
	}
	want, _ := sign(store.Credentials{AccessKey: cred[0], SecretKey: secret}, region, r.Method, r.URL.Path, query, headers, unsigned, when)
	if !hmac.Equal([]byte(want), []byte(q.Get("X-Amz-Signature"))) {
		return "", nil, fmt.Errorf("signature does not match")
	}
	return cred[0], names, nil
}

// PathKey splits a path-style request path /<bucket>/<key> as the stand-in serves it.
func PathKey(u *url.URL) (string, string) {
	path, _ := url.PathUnescape(u.EscapedPath())
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return bucket, key
}
