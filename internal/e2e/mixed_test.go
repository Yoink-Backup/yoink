// Package e2e_test runs the platform's data path across backends of different kinds: one tier's plan whose capture
// site lies on S3 (VersityGW, the shipped recovery service's object store), and whose copies lie on Azure Blob
// (Azurite) and Google Cloud Storage (the stand-in internal/gcs/gcstest, since no emulator serves its XML API).
package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

var classes = []string{"points", "objects", "records"}

// versityGW starts the shipped recovery service's object store, the image and settings procedures/object-sets declares,
// with a bucket per class, and returns the S3 stores of those buckets.
func versityGW(t *testing.T) map[string]store.Store {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "procedures", "object-sets", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		ProcedureCatalog struct {
			SharedRuntimes map[string]struct {
				Image struct {
					Digest  string `json:"digest"`
					Sources []struct {
						Registry string `json:"registry"`
					} `json:"sources"`
				} `json:"image"`
			} `json:"sharedRuntimes"`
			SharedRecoveryServices map[string]struct {
				Env map[string]string `json:"env"`
			} `json:"sharedRecoveryServices"`
		} `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	image := values.ProcedureCatalog.SharedRuntimes["object-store-server"].Image
	env := map[string]string{}
	for k, v := range values.ProcedureCatalog.SharedRecoveryServices["private-s3"].Env {
		env[k] = v
	}
	env["ROOT_ACCESS_KEY"], env["ROOT_SECRET_KEY"] = "capture-access", "capture-secret"
	base := storetest.Start(t, storetest.Emulator{Image: image.Sources[0].Registry + "@" + image.Digest, Port: "7070", Env: env,
		Tmpfs: []string{values.ProcedureCatalog.SharedRecoveryServices["private-s3"].Env["VGW_BACKEND_ARG"]}})
	storetest.WaitReady(t, http.DefaultClient, base+env["VGW_HEALTH"])
	c := s3.New(env["VGW_REGION"], func(bucket string) string { return base + "/" + bucket }, store.Credentials{AccessKey: "capture-access", SecretKey: "capture-secret"})
	out := map[string]store.Store{}
	for _, class := range classes {
		if err := c.CreateBucket(context.Background(), "s3-"+class); err != nil {
			t.Fatal(err)
		}
		out[class] = c.Bucket("s3-" + class)
	}
	return out
}

// azurite starts Azure's emulator with an account of a fresh key and a container per class.
func azurite(t *testing.T) map[string]store.Store {
	t.Helper()
	key := make([]byte, 64)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	keyText := base64.StdEncoding.EncodeToString(key)
	base := storetest.Start(t, storetest.Emulator{
		Image: "mcr.microsoft.com/azure-storage/azurite@sha256:647c63a91102a9d8e8000aab803436e1fc85fbb285e7ce830a82ee5d6661cf37", // 3.35.0
		Port:  "10000", Args: []string{"azurite-blob", "--blobHost", "0.0.0.0", "--skipApiVersionCheck", "--disableProductStyleUrl"},
		Env: map[string]string{"AZURITE_ACCOUNTS": "yoinklab:" + keyText},
	})
	storetest.WaitReady(t, http.DefaultClient, base+"/yoinklab")
	out := map[string]store.Store{}
	for _, class := range classes {
		c, err := azblob.New(azblob.Config{Endpoint: base + "/yoinklab", Container: "azure-" + class, AccountKey: true,
			Key: store.Credentials{AccessKey: "yoinklab", SecretKey: keyText}})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Create(context.Background()); err != nil {
			t.Fatal(err)
		}
		out[class] = c
	}
	return out
}

// gcsStandIn starts the Google Cloud Storage stand-in with a bucket per class.
func gcsStandIn(t *testing.T, days map[string]int) (map[string]store.Store, *gcstest.Server) {
	t.Helper()
	srv := gcstest.New(map[string]string{"GOOG1COPIER": "copier-secret"}, "gcs-points", "gcs-objects", "gcs-records")
	t.Cleanup(srv.Close)
	out := map[string]store.Store{}
	for _, class := range classes {
		b, err := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "gcs-" + class, Days: days[class],
			Key: store.Credentials{AccessKey: "GOOG1COPIER", SecretKey: "copier-secret"}})
		if err != nil {
			t.Fatal(err)
		}
		out[class] = b
	}
	return out, srv
}

// placementOf is one tier, mixed, whose plan captures at site-s3 and copies from there to site-azure and site-gcs.
func placementOf(t *testing.T, days map[string]int) placement.Placement {
	t.Helper()
	var objects []unstructured.Unstructured
	obj := func(kind, name string, spec map[string]any) {
		objects = append(objects, unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/" + api.Version, "kind": kind, "metadata": map[string]any{"name": name}, "spec": spec,
		}})
	}
	backends := map[string]map[string]any{
		"s3":    {"driver": "s3", "endpoint": "https://s3.region-a.example.com", "region": "region-a", "addressing": "path"},
		"azure": {"driver": "azureBlob", "endpoint": "https://account-b.blob.example.com", "credential": "accountKey"},
		"gcs":   {"driver": "gcs", "endpoint": "https://storage.example.com"},
	}
	mechanisms := map[string]string{"s3": "s3ObjectLock", "azure": "azureVersionImmutability", "gcs": "gcsObjectRetention"}
	for kind, b := range backends {
		refs := map[string]any{}
		for _, class := range classes {
			backend := map[string]any{"provisionedBucketRef": kind + "-" + class}
			for k, v := range b {
				backend[k] = v
			}
			obj("BackupStore", kind+"-"+class, map[string]any{"backend": backend, "immutability": map[string]any{
				"mechanism": mechanisms[kind], "mode": "COMPLIANCE", "bucketDefault": map[string]any{"days": int64(days[class])}}})
			refs[class] = kind + "-" + class
		}
		obj("BackupSite", "site-"+kind, map[string]any{"failureDomain": "domain-" + kind, "access": "online", "stores": refs})
	}
	obj("BackupPlan", "mixed", map[string]any{
		"copies": []any{
			map[string]any{"name": "primary", "siteRef": "site-s3", "storeClass": "points", "from": []any{"capture"}},
			map[string]any{"name": "azure", "siteRef": "site-azure", "storeClass": "points", "from": []any{"primary"}},
			map[string]any{"name": "gcs", "siteRef": "site-gcs", "storeClass": "points", "from": []any{"primary"}},
		},
		"recordCopies": []any{
			map[string]any{"siteRef": "site-s3", "storeClass": "records"},
			map[string]any{"siteRef": "site-azure", "storeClass": "records"},
			map[string]any{"siteRef": "site-gcs", "storeClass": "records"},
		},
		"requiredIndependentDomains": int64(3),
	})
	obj("RetentionStrategy", "mixed", map[string]any{"engine": "calendar/v1", "windows": []any{
		map[string]any{"select": map[string]any{"everySealedPoint": true}, "keepFor": "1d", "copies": []any{"primary", "azure", "gcs"}},
	}})
	obj("BackupTier", "mixed", map[string]any{"captureEvery": "6h", "planRef": "mixed", "retentionRef": "mixed"})
	p, err := placement.FromObjects(objects, placement.Options{CaptureSite: "site-s3", DefaultTier: "mixed", ObjectsClass: "objects"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.PlanOf("mixed"); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestOneTiersCopiesLieOnThreeBackends: a point sealed through grants into the S3 capture site, copied by the copier to
// the Azure and the Google Cloud Storage sites, and fetched through grants from each copy, decrypts to what was sealed.
func TestOneTiersCopiesLieOnThreeBackends(t *testing.T) {
	ctx := context.Background()
	days := map[string]int{"points": 30, "objects": 60, "records": 730}
	byName := map[string]store.Store{}
	for kind, stores := range map[string]map[string]store.Store{"s3": versityGW(t), "azure": azurite(t)} {
		for class, st := range stores {
			byName[kind+"-"+class] = st
		}
	}
	gcsStores, gcsSrv := gcsStandIn(t, days)
	for class, st := range gcsStores {
		byName["gcs-"+class] = st
	}
	pl := placementOf(t, days)

	// the seal: each part and the manifest through a grant of the capture store, as the broker hands them to the worker
	identity, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{identity.Recipient().String()})
	ds := repository.DataSet{Cluster: "steel", Namespace: "shop", Name: "orders"}
	run := repository.NewRun(time.Now().Add(-time.Minute))
	capture := byName["s3-points"]
	upload := func(ctx context.Context, name string, body []byte) error {
		key, err := ds.ObjectKey(run, name)
		if err != nil {
			return err
		}
		g, err := capture.GrantPut(key, store.SumsOf(body), 15*time.Minute)
		if err != nil {
			return err
		}
		resp, err := store.Send(ctx, http.DefaultClient, g, body)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("the sealed %s's upload answered %d", name, resp.StatusCode)
		}
		return nil
	}
	plain := bytes.Repeat([]byte("orders of the shop "), 200_000) // several parts
	payload, err := repository.Write(ctx, bytes.NewReader(plain), recipients, upload, 1<<20, "format-of-an-earlier-engine")
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "mixed", Recipients: []string{identity.Recipient().String()}, Payload: payload}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}

	// the copier's pass, each store opened by its driver
	c := &copier.Copier{
		Platform: config.Platform{Cluster: "steel"}, Placement: pl,
		Store: func(_ string, st placement.Store) (store.Store, error) { return byName[st.Name], nil },
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	res, err := c.Once(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied < 2 {
		t.Fatalf("the pass copied %+v", res)
	}

	// the fetch: each copy's manifest and parts through grants, decrypted and checked against the manifest
	for _, name := range []string{"s3-points", "azure-points", "gcs-points"} {
		st := byName[name]
		listed, err := st.List(ctx, "steel/")
		if err != nil {
			t.Fatal(err)
		}
		backups := repository.Catalog(listed)[ds]
		if len(backups) != 1 || backups[0].Run != run {
			t.Fatalf("%s holds %+v", name, backups)
		}
		read := func(ctx context.Context, part string) ([]byte, error) {
			g, err := st.GrantGet(backups[0].Dir+part, "", time.Hour)
			if err != nil {
				return nil, err
			}
			resp, err := store.Send(ctx, http.DefaultClient, g, nil)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s: a granted read of %s answered %d", name, part, resp.StatusCode)
			}
			return store.ReadLimited(resp.Body, repository.PartSize+1<<20)
		}
		raw, err := read(ctx, repository.ManifestName)
		if err != nil {
			t.Fatal(err)
		}
		got, err := repository.ReadManifest(raw)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := repository.Fetch(ctx, read, got, &out, identity); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !bytes.Equal(out.Bytes(), plain) {
			t.Fatalf("%s restores %d bytes, not the %d sealed", name, out.Len(), len(plain))
		}
	}
	// the one backend here that enforces its lock locked every copied object for the class's days
	for _, p := range payload.Parts {
		key, _ := ds.ObjectKey(run, p.Name)
		o := gcsSrv.Live("gcs-points", key)
		if o == nil || o.LockMode != store.Compliance || o.LockUntil.Before(time.Now().AddDate(0, 0, days["points"])) {
			t.Fatalf("the Google Cloud Storage copy of %s is locked %+v", p.Name, o)
		}
	}
}
