package archive

import (
	"testing"
	"time"
)

func TestListingReleasesExpiredNamespacesAndKeepsFreshOnes(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	p := Points{Now: func() time.Time { return now }}
	list := func(namespace string) {
		t.Helper()
		if _, err := p.List(t.Context(), namespace); err != nil {
			t.Fatal(err)
		}
	}
	list("older")
	now = now.Add(PointsTTL / 2)
	list("current")
	cachedAt := now
	now = now.Add(PointsTTL / 2)
	list("current")
	if _, ok := p.cache["older"]; ok {
		t.Error("still retaining an expired namespace that nobody requested again")
	}
	if current, ok := p.cache["current"]; !ok || !current.at.Equal(cachedAt) {
		t.Fatal("the current namespace lost its unexpired listing")
	}
}
