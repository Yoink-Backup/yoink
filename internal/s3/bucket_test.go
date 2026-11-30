package s3_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

func TestBucketIsAStore(t *testing.T) {
	stand := s3test.New(map[string]string{"writer": "w"})
	defer stand.Close()
	stand.AddBucket("repository", "region-a", 30, map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List, s3test.GetVersion, s3test.ListVersions}})
	storetest.Run(t, storetest.Backend{
		Store: stand.Client("region-a", "writer").Bucket("repository"), HTTP: stand.Server.Client(), LockDays: 30, Versions: true,
	})
}

func TestABucketRemoves(t *testing.T) {
	stand := s3test.New(map[string]string{"logs": "l"})
	defer stand.Close()
	stand.AddBucket("logs", "region-a", 0, map[string][]string{"logs": {s3test.Put, s3test.Get, s3test.List, s3test.Delete}})
	storetest.RunRemover(t, stand.Client("region-a", "logs").Bucket("logs"))
}
