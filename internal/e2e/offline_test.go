package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// TestOfflineRestoreReadsEveryBackend: `yoink --offline restore` lists, reads and decrypts a point of each backend kind
// through that kind's driver, as --driver names it: S3 (VersityGW), Azure Blob (Azurite) and Google Cloud Storage
// (the stand-in), with nothing but a key and the escrowed key.
func TestOfflineRestoreReadsEveryBackend(t *testing.T) {
	ctx := context.Background()
	gcsStores, _ := gcsStandIn(t, map[string]int{"points": 30, "objects": 60, "records": 730})
	backends := map[string]map[string]store.Store{"s3": versityGW(t), "azureBlob": azurite(t), "gcs": gcsStores}
	identity, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{identity.Recipient().String()})
	ds := repository.DataSet{Cluster: "steel", Namespace: "shop", Name: "orders"}
	run := repository.NewRun(time.Now().Add(-time.Minute))
	plain := bytes.Repeat([]byte("orders of the shop "), 200_000) // several parts
	for driver, stores := range backends {
		points := stores["points"]
		upload := func(ctx context.Context, name string, body []byte) error {
			key, err := ds.ObjectKey(run, name)
			if err != nil {
				return err
			}
			_, err = points.Put(ctx, key, body, true)
			return err
		}
		payload, err := repository.Write(ctx, bytes.NewReader(plain), recipients, upload, 1<<20, repository.PointArchive)
		if err != nil {
			t.Fatalf("%s: %v", driver, err)
		}
		m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "mixed", Recipients: []string{identity.Recipient().String()}, Payload: payload}
		if err := repository.Commit(ctx, m, upload); err != nil {
			t.Fatalf("%s: %v", driver, err)
		}
	}
	for driver, stores := range backends {
		t.Run(driver, func(t *testing.T) {
			var out, errs bytes.Buffer
			var opened []backend.Spec
			env := &offline.Env{In: strings.NewReader(""), Out: &out, Err: &errs, Version: "test", Now: time.Now,
				// the emulators answer at local addresses: the store of the Spec's driver, which the flags chose
				Open: func(spec backend.Spec, _ store.Credentials) (store.Store, error) {
					opened = append(opened, spec)
					if spec.Driver != driver || spec.Bucket != "points" {
						return nil, fmt.Errorf("opened %+v", spec)
					}
					return stores["points"], nil
				},
				Getenv: func(k string) string {
					return map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": "restore"}[k]
				},
				Secret: func(string) (string, error) { return identity.String(), nil },
			}
			to := t.TempDir()
			args := []string{"restore", "shop/orders", "--to", to, "--bucket", "region-x/points", "--region-endpoint", "region-x=https://storage.example.com", "--driver", "region-x=" + driver}
			if driver == "azureBlob" {
				args = append(args, "--account-key", "region-x")
			}
			if code := offline.Main(ctx, args, env); code != 0 {
				t.Fatalf("exit %d: %s%s", code, &out, &errs)
			}
			got, err := os.ReadFile(filepath.Join(to, "steel-shop-orders-"+run+".tar"))
			if err != nil || !bytes.Equal(got, plain) || len(opened) != 1 {
				t.Fatalf("restored %d of %d bytes, opened %+v: %v", len(got), len(plain), opened, err)
			}
		})
	}
}
