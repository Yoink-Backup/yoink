package offline

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestMultipartObjectTriesItsLastReadableReplicaFirst(t *testing.T) {
	var sites pointSites
	var replicas []*s3test.Server
	for _, region := range []string{"east", "west"} {
		replica := s3test.New(map[string]string{"reader": "fixture"})
		t.Cleanup(replica.Close)
		replica.AddBucket("objects", region, 30, map[string][]string{"reader": {s3test.ListVersions, s3test.GetVersion}})
		sites = append(sites, pointCopy{site: site{location: location{region: region, objects: "objects"}, objectStore: replica.Client(region, "reader").Bucket("objects")}})
		replicas = append(replicas, replica)
	}
	ds := repository.DataSet{Cluster: "cell", Namespace: "shop", Name: "orders"}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	object := repository.BucketObject{ID: repository.NewObjectID()}
	var want bytes.Buffer
	// The second site holds the first three parts. The last part requires falling back to the first.
	for i, replica := range []*s3test.Server{replicas[1], replicas[1], replicas[1], replicas[0]} {
		plain := []byte(fmt.Sprintf("part %d", i))
		want.Write(plain)
		sealed, err := repository.Seal(plain, []age.Recipient{id.Recipient()})
		if err != nil {
			t.Fatal(err)
		}
		name := repository.ObjectPartName(object.ID, i)
		key, err := ds.ObjectPartKey(name)
		if err != nil {
			t.Fatal(err)
		}
		replica.Store("objects", key, sealed, time.Now(), nil)
		object.Parts = append(object.Parts, repository.ObjectPart{Name: name, Size: int64(len(sealed)), SHA256: store.Checksum(sealed)})
	}
	object.Size = int64(want.Len())
	object.SHA256 = fmt.Sprintf("%x", sha256.Sum256(want.Bytes()))
	var got bytes.Buffer
	if err := writeObject(t.Context(), sites, ds, object, &got, id); err != nil || !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("restored %q: %v", got.Bytes(), err)
	}
	// One unsuccessful search, then a version listing and a GET for the last part.
	if n := replicas[0].Count(http.MethodGet); n != 3 {
		t.Fatalf("first replica received %d GETs, want 3", n)
	}
}
