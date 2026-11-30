// Package archivetest gives the archive's tests a log store over a test bucket and step logs to keep in it, and a
// cluster's pair of repositories with the points to seed them with.
package archivetest

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"filippo.io/age"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Bucket is the test bucket's name.
const Bucket = "cluster-logs"

// Store is a log store over a fresh test bucket, which the server it returns holds.
func Store(t *testing.T) (archive.Store, *s3test.Server) {
	t.Helper()
	srv := s3test.New(map[string]string{"logs": "secret"})
	t.Cleanup(srv.Close)
	srv.AddBucket(Bucket, "region-a", 0, map[string][]string{"logs": {s3test.Put, s3test.Get, s3test.List, s3test.Delete}})
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	client := srv.Client("region-a", "logs")
	return archive.Store{Open: func() (store.Store, error) { return client.Bucket(Bucket), nil }, Identity: id}, srv
}

// StepLog is the kept log of a Backup's step attempt, kept 30 days.
func StepLog(ns, uid, step, pod, log string) *archive.StepLog {
	return &archive.StepLog{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: archive.Name(uid, step, pod),
			Labels: map[string]string{archive.LabelRun: uid, archive.LabelStep: step, archive.LabelAttempt: pod}},
		Spec: archive.StepLogSpec{Run: archive.RunReference{Kind: "Backup", Name: "orders-1", UID: uid}, Step: step, Pod: pod,
			Container: "step", Bytes: int64(len(log)), Original: int64(len(log))},
		Log: log,
	}
}

// The tests' points: the cluster, its in-region and remote repository and the read-only key of the catalog identity.
const (
	Cluster    = "lab"
	PointsA    = "points-a"
	PointsB    = "points-b"
	CatalogKey = "catalog"
)

// DataSets are the DataSets that exist now, by namespace/name, with their UIDs.
type DataSets map[string]string

// DataSet answers from the map.
func (d DataSets) DataSet(_ context.Context, namespace, name string) (string, bool, error) {
	uid, ok := d[namespace+"/"+name]
	return uid, ok, nil
}

// Points reads the points of a fresh pair of repositories, region-a and region-b, each locking its objects 30 days, with
// the catalog's key, which may only list and read them; the DataSets that exist are the map it returns.
func Points(t *testing.T) (*archive.Points, *s3test.Server, DataSets) {
	t.Helper()
	srv := s3test.New(map[string]string{CatalogKey: "secret", "writer": "secret"})
	t.Cleanup(srv.Close)
	for bucket, region := range map[string]string{PointsA: "region-a", PointsB: "region-b"} {
		srv.AddBucket(bucket, region, 30, map[string][]string{CatalogKey: {s3test.Get, s3test.List}})
	}
	exist := DataSets{}
	return &archive.Points{
		Cluster:      Cluster,
		Repositories: []archive.Repository{{Site: "region-a", Bucket: PointsA}, {Site: "region-b", Bucket: PointsB}},
		Open: func(site, bucket string) (store.Store, error) {
			return srv.Client(site, CatalogKey).Bucket(bucket), nil
		},
		DataSets: exist,
	}, srv, exist
}

// Point is a point to write into a repository as a seal writes it.
type Point struct {
	Namespace, DataSet, Run string
	// Kind is the manifest's kind; a procedure point also has its catalog (for DataSetUID and its subject, a
	// postgres-operator Cluster named after the data set) and its file list (Files), and records its Backup.
	Kind       string
	DataSetUID string
	Backup     string
	Files      []archive.PointFile
	// Checks are further checks of the manifest, such as the point's data bytes (chunkBytes, objectBytes)
	Checks map[string]string
}

// Seed writes the point into the bucket, its one part first and its manifest last, and returns its ID.
func Seed(t *testing.T, srv *s3test.Server, bucket string, p Point) string {
	t.Helper()
	d := repository.DataSet{Cluster: Cluster, Namespace: p.Namespace, Name: p.DataSet}
	dir, err := d.BackupDir(p.Run)
	if err != nil {
		t.Fatal(err)
	}
	started, _ := repository.RunTime(p.Run)
	part := []byte("sealed part of " + p.DataSet)
	m := repository.Manifest{
		Format: repository.Format, Kind: p.Kind, DataSet: d, Run: p.Run, Tier: "T1", Started: started,
		Finished: started.Add(90 * time.Second), Program: "v0.24.0", Engine: map[string]string{"server": "17"},
		Recipients: []string{"age1lab"},
		Payload: repository.Payload{Format: repository.PointArchive, Size: 4096, SHA256: base64.StdEncoding.EncodeToString(make([]byte, 32)),
			Parts: []repository.Part{{Name: repository.PartName(0), Size: int64(len(part)), SHA256: store.Checksum(part)}}},
		Checks: map[string]string{},
	}
	for k, v := range p.Checks {
		m.Checks[k] = v
	}

	at := started.Add(2 * time.Minute)
	srv.Store(bucket, dir+repository.PartName(0), part, at, nil)
	if p.Kind == "procedure" {
		ds := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"subjectRef": map[string]any{"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster", "name": p.DataSet}}}}
		ds.SetAPIVersion(api.Group + "/" + api.Version)
		ds.SetKind("DataSet")
		ds.SetNamespace(p.Namespace)
		ds.SetName(p.DataSet)
		ds.SetUID(types.UID(p.DataSetUID))
		catalog, err := json.Marshal(enrollment.CaptureCatalog{Version: 1, Cluster: Cluster, DataSet: ds})
		if err != nil {
			t.Fatal(err)
		}
		// the seal's file list: procedure.Input, whose SHA-256 is its digest
		inputs := make([]procedure.Input, len(p.Files))
		for i, f := range p.Files {
			inputs[i] = procedure.Input{Path: f.Path, Bytes: f.Bytes, Digest: f.SHA256}
		}
		evidence, err := json.Marshal(inputs)
		if err != nil {
			t.Fatal(err)
		}
		srv.Store(bucket, dir+repository.CatalogName, catalog, at, nil)
		srv.Store(bucket, dir+repository.EvidenceName, evidence, at, nil)
		m.Checks["catalog"] = fmt.Sprintf("sha256:%x", sha256.Sum256(catalog))
		m.Checks["evidence"] = fmt.Sprintf("sha256:%x", sha256.Sum256(evidence))
		m.Checks["backup"] = p.Backup
	}
	raw, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	srv.Store(bucket, dir+repository.ManifestName, raw, at, nil)
	return repository.PointID(raw)
}
