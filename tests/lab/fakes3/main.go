// Command fakes3 is the kind lab's object storage (tests/test_lab_yoink_api.py): the tests' S3 server
// (internal/s3/s3test) on a fixed address, so the archive API runs against it in a cluster. It holds the log bucket, which its
// one key may write, read, list and delete, and the points' repositories, one bucket per region locking its objects 30
// days, which the catalog identity's key may only list and read. A seed file (FAKES3_SEED, optional) holds objects to
// start the repositories with: {"<bucket>": {"<key>": "<base64 body>"}}.
package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

func main() {
	access, secret, bucket := os.Getenv("FAKES3_ACCESS_KEY"), os.Getenv("FAKES3_SECRET_KEY"), os.Getenv("FAKES3_BUCKET")
	catalogAccess, catalogSecret, points := os.Getenv("FAKES3_CATALOG_ACCESS_KEY"), os.Getenv("FAKES3_CATALOG_SECRET_KEY"), os.Getenv("FAKES3_POINTS")
	if access == "" || secret == "" || bucket == "" || catalogAccess == "" || catalogSecret == "" || points == "" {
		log.Fatal("fakes3 needs FAKES3_ACCESS_KEY, FAKES3_SECRET_KEY, FAKES3_BUCKET, FAKES3_CATALOG_ACCESS_KEY, FAKES3_CATALOG_SECRET_KEY and FAKES3_POINTS (<region>=<bucket>,…)")
	}
	srv := s3test.New(map[string]string{access: secret, catalogAccess: catalogSecret})
	srv.AddBucket(bucket, "region-a", 0, map[string][]string{access: {s3test.Put, s3test.Get, s3test.List, s3test.Delete}})
	for _, pair := range strings.Split(points, ",") {
		region, name, ok := strings.Cut(pair, "=")
		if !ok {
			log.Fatalf("FAKES3_POINTS: %q is no <region>=<bucket>", pair)
		}
		srv.AddBucket(name, region, 30, map[string][]string{catalogAccess: {s3test.Get, s3test.List}})
	}
	if file := os.Getenv("FAKES3_SEED"); file != "" {
		if err := seed(srv, file); err != nil {
			log.Fatal(err)
		}
	}
	target, err := url.Parse(srv.URL)
	if err != nil {
		log.Fatal(err)
	}
	// the proxy keeps the request's Host, which the signature binds
	log.Fatal(http.ListenAndServe(":9000", httputil.NewSingleHostReverseProxy(target)))
}

// seed stores the seed file's objects; a seed file that is not there seeds nothing.
func seed(srv *s3test.Server, file string) error {
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var objects map[string]map[string]string
	if err := json.Unmarshal(raw, &objects); err != nil {
		return err
	}
	for bucket, keys := range objects {
		if srv.Buckets[bucket] == nil {
			return errors.New("the seed names the bucket " + bucket + ", which fakes3 does not hold")
		}
		for key, body := range keys {
			b, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				return err
			}
			srv.Store(bucket, key, b, time.Now(), nil)
		}
	}
	return nil
}
