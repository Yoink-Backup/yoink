package reader

import (
	"math"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestLargeListingsAndProjectionsStayWithinByteCounterRange(t *testing.T) {
	now := time.Now()
	key := "steel/shop/db/objects/"
	listing := &bucketListing{written: map[string]*writes{}, wrong: map[string]int{}}
	locks := &lockCache{entries: map[lockID]uint16{}}
	for _, o := range []store.Object{
		{Key: key + "first", LastModified: now.Add(-48 * time.Hour)},
		{Key: key + "second", LastModified: now, Size: math.MaxInt64 - 1},
		{Key: key + "third", LastModified: now, Size: 2},
	} {
		listing.add(o, locks)
	}
	s := measure(listing.written, GrowthWindow, now)["shop/db"]
	if s.stored != math.MaxInt64 || s.recent != math.MaxInt64 || s.later != math.MaxInt64 {
		t.Errorf("listing totals: %+v", s)
	}
	s = repositorySize{oldest: now.Add(-48 * time.Hour), stored: 1 << 62, recent: 1 << 61}
	if got := project(s, 30, GrowthWindow, 0, 0, now); got != math.MaxInt64 {
		t.Errorf("projected %d bytes", got)
	}
}
