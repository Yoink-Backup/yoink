package backend_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestEveryDriverMeetsThePlatformsRequirements(t *testing.T) {
	for _, d := range backend.Drivers {
		caps, ok := backend.Capabilities(d)
		if !ok || caps.Driver != d {
			t.Fatalf("%s: %+v", d, caps)
		}
		if missing := caps.Missing(store.Compliance); len(missing) > 0 {
			t.Errorf("%s lacks %v", d, missing)
		}
	}
	if _, ok := backend.Capabilities("nfs"); ok {
		t.Error("an unknown driver has capabilities")
	}
}

func TestCheckRefusesWhatADriverCannotUse(t *testing.T) {
	for name, s := range map[string]backend.Spec{
		"unknown driver": {Driver: "nfs", Endpoint: "https://x.example.com", Bucket: "b"},
		"no bucket":      {Driver: "s3", Endpoint: "https://s3.example.com", Region: "r"},
		"plain http":     {Driver: "azureBlob", Endpoint: "http://account.example.com", Bucket: "b"},
		"s3 sans region": {Driver: "s3", Endpoint: "https://s3.example.com", Bucket: "b"},
	} {
		if err := backend.Check(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, s := range map[string]backend.Spec{
		"s3":    {Driver: "s3", Endpoint: "https://s3.example.com", Region: "r", Bucket: "b"},
		"azure": {Driver: "azureBlob", Endpoint: "https://account.blob.example.com", Bucket: "c"},
		"gcs":   {Driver: "gcs", Endpoint: "https://storage.example.com", Bucket: "b", Days: 30},
	} {
		if err := backend.Check(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
