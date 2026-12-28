package offline

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

const auditPurpose = "application/vnd.yoink.version-lock-audit.v1+json"

type versionAudit struct {
	Version        int        `json:"version"`
	Point          string     `json:"pointDigest"`
	Site           string     `json:"site"`
	BucketURL      string     `json:"bucketURL"`
	Region         string     `json:"region"`
	Size           int64      `json:"objectsSize"`
	Digest         string     `json:"objectsSHA256"`
	RecoverThrough time.Time  `json:"recoverThrough"`
	DisposeBy      *time.Time `json:"disposeBy,omitempty"`
}

type lockObservation struct {
	Started        time.Time  `json:"startedAt"`
	State          string     `json:"state"`
	Reason         string     `json:"reason,omitempty"`
	ReadHTTPStatus int        `json:"readHTTPStatus,omitempty"`
	Observed       time.Time  `json:"observedAt"`
	Mode           string     `json:"mode,omitempty"`
	Hold           string     `json:"legalHold,omitempty"`
	Until          *time.Time `json:"lockUntil,omitempty"`
}

// A current delete marker cannot establish absence of an individual version.
func observeVersion(ctx context.Context, b *s3.Bucket, obj versionRef, scope versionAudit, now func() time.Time) lockObservation {
	started := now().UTC()
	h, err := b.Client.HeadVersion(ctx, b.Name, obj.Key, obj.Version)
	o := lockObservation{State: "unverified", Started: started, Observed: now().UTC()}
	if store.StatusOf(err) == http.StatusNotFound {
		// Record when the complete listing started as well as when it finished.
		// An absence first seen after a disposal deadline cannot date deletion.
		listedAt := o.Observed
		absent, listErr := b.Client.VersionAbsent(ctx, b.Name, obj.Key, obj.Version)
		o.Observed = now().UTC()
		if listErr != nil {
			o.Reason, o.ReadHTTPStatus = "VersionListingUnavailable", store.StatusOf(listErr)
			return o
		}
		if !absent {
			o.Reason = "HeadAndListingDisagree"
			return o
		}
		switch {
		case !o.Observed.After(scope.RecoverThrough):
			o.State = "missingDuringRecoveryWindow"
		case !listedAt.After(scope.RecoverThrough):
			o.Reason = "ObservationCrossedRecoveryDeadline"
		case scope.DisposeBy != nil && o.Observed.After(*scope.DisposeBy):
			o.State = "absentTimingUnknown"
		default:
			o.State = "absentAfterRecoveryWindow"
		}
		return o
	}
	if err != nil {
		o.Reason, o.ReadHTTPStatus = "VersionHeadUnavailable", store.StatusOf(err)
		return o
	}
	if h.Get(s3.HeaderVersionID) != obj.Version {
		o.Reason = "VersionIdentityMismatch"
		return o
	}
	o.Mode, o.Hold = h.Get(s3.HeaderLockMode), h.Get(s3.HeaderLegalHold)
	if o.Hold == "" {
		hold, holdErr := b.Client.LegalHoldVersion(ctx, b.Name, obj.Key, obj.Version)
		o.Observed = now().UTC()
		if holdErr == nil {
			o.Hold = hold
		} else {
			o.Reason, o.ReadHTTPStatus = "LegalHoldUnavailable", store.StatusOf(holdErr)
		}
	}
	until, err := time.Parse(time.RFC3339, h.Get(s3.HeaderLockUntil))
	if err == nil {
		o.Until = &until
	}
	switch {
	case scope.DisposeBy != nil && !o.Started.Before(*scope.DisposeBy):
		o.State = "presentAtOrPastDisposalDeadline"
	case scope.DisposeBy != nil && !o.Observed.Before(*scope.DisposeBy):
		o.Reason = "ObservationCrossedDisposalDeadline"
	case o.Hold == "ON":
		o.State = "held"
	case scope.DisposeBy != nil && o.Until != nil && until.After(*scope.DisposeBy):
		o.State = "lockedBeyondDisposalDeadline"
	case o.Mode == "" || o.Until == nil:
		o.Reason, o.ReadHTTPStatus = "RetentionMetadataUnavailable", 0
	case o.Hold != "OFF":
		o.Reason = "LegalHoldUnavailable"
	case o.Mode != "COMPLIANCE" || until.Before(scope.RecoverThrough):
		o.State = "insufficientLock"
	default:
		o.State = "lockVerified"
	}
	return o
}

func (e *Env) auditVersions(ctx context.Context, args []string) error {
	fs := flagset.New("--offline audit-versions", flag.ContinueOnError)
	var stores storeOptions
	stores.flags(fs)
	stores.dataSiteFlag(fs)
	var keys stringList
	fs.Var(&keys, "audit-key", "independent version requirements authority PEM")
	statement := fs.String("receipt", "", "signed lock and disposal requirements for one batch")
	list := fs.String("objects", "", "exact site-local object versions")
	point := fs.String("point-digest", "", "expected signed recovery point or set payload digest")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *statement == "" || *list == "" || len(keys) == 0 || stores.inventory == "" || stores.dataSite == "" || !kitDigest.MatchString(*point) {
		return usageError{errors.New("audit-versions needs a point digest, signed site inventory, selected site, signed audit receipt and exact versions")}
	}
	raw, err := dsse.Read(*statement, auditPurpose, keys)
	if err != nil {
		return err
	}
	var scope versionAudit
	if err := strictjson.Decode(raw, &scope); err != nil {
		return err
	}
	if scope.Version != 1 || scope.Point != *point || scope.Site != stores.dataSite || scope.BucketURL == "" || !signingRegion.MatchString(scope.Region) || scope.RecoverThrough.IsZero() || (scope.DisposeBy != nil && scope.DisposeBy.Before(scope.RecoverThrough)) {
		return errors.New("invalid or mismatched version audit requirements")
	}
	objects, err := exactVersions(*list, scope.Size, scope.Digest)
	if err != nil {
		return err
	}
	sites, err := e.sites(stores)
	if err != nil {
		return err
	}
	if len(sites) != 1 {
		return errors.New("version audit requires a single inventory site")
	}
	site := sites[0]
	if site.accessErr != nil {
		return site.accessErr
	}
	if site.url != scope.BucketURL || site.region != scope.Region {
		return errors.New("audit site origin, bucket or region differs from signed requirements")
	}
	bucket, err := site.s3Bucket("audit-versions")
	if err != nil {
		return err
	}
	scopeDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	out := terminal.JSON(e.Out)
	var findings int
	for i, obj := range objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := observeVersion(ctx, bucket, obj, scope, e.Now)
		if row.State != "lockVerified" && row.State != "absentAfterRecoveryWindow" {
			findings++
		}
		if err := out.Encode(struct {
			Point        string `json:"pointDigest"`
			Site         string `json:"site"`
			Digest       string `json:"objectsSHA256"`
			Index        int    `json:"objectIndex"`
			Requirements string `json:"requirementsSHA256"`
			lockObservation
		}{scope.Point, scope.Site, scope.Digest, i, scopeDigest, row}); err != nil {
			return err
		}
	}
	if findings > 0 {
		return fmt.Errorf("%d version audit findings", findings)
	}
	return nil
}
