package offline

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
)

type recoveryInventory struct {
	PayloadDigest string    `json:"-"`
	Version       int       `json:"version"`
	IssuedAt      time.Time `json:"issuedAt"`
	Sites         []struct {
		ID    string    `json:"id"`
		State string    `json:"state"`
		Store storeFile `json:"store"`
	} `json:"sites"`
}

func readInventory(path, pin string, keys []string) (recoveryInventory, error) {
	var inv recoveryInventory
	raw, err := dsse.Read(path, "application/vnd.yoink.recovery-inventory.v1+json", keys)
	if err != nil {
		return inv, err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if pin != "" && pin != digest {
		return inv, errors.New("signed recovery inventory differs from the independently pinned payload")
	}
	if err := strictjson.Decode(raw, &inv); err != nil {
		return inv, err
	}
	inv.PayloadDigest = digest
	if inv.Version != 1 || inv.IssuedAt.IsZero() || len(inv.Sites) == 0 || len(inv.Sites) > 128 {
		return inv, errors.New("invalid recovery inventory version, issuance time or site list")
	}
	ids, origins := map[string]bool{}, map[string]bool{}
	for _, s := range inv.Sites {
		if !signingRegion.MatchString(s.ID) || ids[s.ID] || (s.State != "active" && s.State != "retired") {
			return inv, errors.New("invalid or duplicate inventory site")
		}
		base, err := s.Store.bucketURL()
		if err != nil {
			return inv, fmt.Errorf("site %s: %w", s.ID, err)
		}
		if origins[base] {
			return inv, fmt.Errorf("duplicate inventory store for %s", s.ID)
		}
		ids[s.ID], origins[base] = true, true
	}
	return inv, nil
}
