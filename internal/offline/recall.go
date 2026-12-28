package offline

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

const recallPurpose = "application/vnd.yoink.archive-recall.v1+json"

type recallBatch struct {
	Version       int       `json:"version"`
	Point         string    `json:"pointDigest"`
	Site          string    `json:"site"`
	BucketURL     string    `json:"bucketURL"`
	Region        string    `json:"region"`
	MaxDays       int       `json:"maxDays"`
	RequestBefore time.Time `json:"requestBefore"`
	Size          int64     `json:"objectsSize"`
	Digest        string    `json:"objectsSHA256"`
}

type versionRef struct {
	Key     string `json:"key"`
	Version string `json:"versionID"`
}

// Authenticate the version list before any store credential is acquired or any temporary recall requested.
func exactVersions(path string, size int64, digest string) ([]versionRef, error) {
	var objects []versionRef
	if err := readSignedJSONFile(path, size, digest, &objects); err != nil {
		return nil, err
	}
	if len(objects) == 0 {
		return nil, errors.New("exact version inventory is empty")
	}
	seen := make(map[versionRef]bool, len(objects))
	for _, o := range objects {
		if len(o.Key) == 0 || len(o.Key) > 1024 || o.Version == "" || o.Version == "null" || len(o.Version) > 1024 || seen[o] {
			return nil, errors.New("invalid or duplicate object version")
		}
		seen[o] = true
	}
	return objects, nil
}

func (e *Env) archiveRecall(ctx context.Context, args []string) error {
	fs := flagset.New("--offline archive-recall", flag.ContinueOnError)
	var stores storeOptions
	stores.flags(fs)
	stores.dataSiteFlag(fs)
	var keys stringList
	fs.Var(&keys, "recall-key", "independent archive inventory authority PEM")
	statement := fs.String("receipt", "", "signed recall batch for the site and point")
	list := fs.String("objects", "", "site-local exact version inventory")
	point := fs.String("point-digest", "", "expected signed point or set payload digest")
	days := fs.Int("request-days", 0, "request this many days of temporary access to archived versions; zero only observes")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *list == "" || *statement == "" || len(keys) == 0 || stores.inventory == "" || stores.dataSite == "" || !kitDigest.MatchString(*point) || *days < 0 {
		return usageError{errors.New("archive-recall needs point digest, inventory and site, authorized recall receipt and exact versions")}
	}
	raw, err := dsse.Read(*statement, recallPurpose, keys)
	if err != nil {
		return err
	}
	var b recallBatch
	if err := strictjson.Decode(raw, &b); err != nil {
		return err
	}
	if b.Version != 1 || b.Point != *point || b.Site != stores.dataSite || b.BucketURL == "" || !signingRegion.MatchString(b.Region) || b.MaxDays <= 0 || b.RequestBefore.IsZero() || *days > b.MaxDays {
		return errors.New("archive recall scope or requested days differ from the signed policy")
	}
	if *days > 0 && !e.Now().Before(b.RequestBefore) {
		return errors.New("archive recall request window closed")
	}
	objects, err := exactVersions(*list, b.Size, b.Digest)
	if err != nil {
		return err
	}
	sites, err := e.sites(stores)
	if err != nil {
		return err
	}
	if len(sites) != 1 {
		return errors.New("recall requires a single named site")
	}
	s := sites[0]
	if s.accessErr != nil {
		return s.accessErr
	}
	if s.url != b.BucketURL || s.region != b.Region {
		return errors.New("recall site origin, bucket or region differs from signed inventory")
	}
	bucket, err := s.s3Bucket("archive-recall")
	if err != nil {
		return err
	}
	var missing, pending int
	encoder := terminal.JSON(e.Out)
	for i, o := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if *days > 0 && !e.Now().Before(b.RequestBefore) {
			return errors.New("archive recall request window closed")
		}
		result, err := bucket.Client.RecallVersion(ctx, bucket.Name, o.Key, o.Version, *days)
		record := struct {
			Point     string `json:"pointDigest"`
			Site      string `json:"site"`
			Inventory string `json:"objectsSHA256"`
			Index     int    `json:"objectIndex"`
			s3.RecallStatus
			Error string `json:"error,omitempty"`
		}{b.Point, b.Site, b.Digest, i, result, ""}
		if err != nil {
			record.State = "unverified"
			var network *url.Error
			switch {
			case store.StatusOf(err) == http.StatusNotFound:
				record.State = "missing"
			case store.StatusOf(err) == http.StatusForbidden || store.StatusOf(err) == http.StatusUnauthorized:
				record.State = "denied"
			case errors.As(err, &network):
				record.State = "unreachable"
			}
			record.Error = store.Keyless(err).Error()
			missing++
		} else if result.State != "available" {
			pending++
		}
		if err := encoder.Encode(record); err != nil {
			return err
		}
	}
	if missing > 0 || pending > 0 {
		return fmt.Errorf("archive inventory has %d unavailable or unverified and %d archived or pending versions", missing, pending)
	}
	return nil
}
