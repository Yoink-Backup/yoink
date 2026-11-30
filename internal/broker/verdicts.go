package broker

import (
	"crypto/sha256"
	"sync"
	"time"
)

// VerdictsFor is how long the broker keeps a token's review and a seal's or a fetch's verdict on its run or point. A seal asks for a grant
// per chunk, hundreds a minute, and each grant asked the API server to review the token and to find the run's
// DataSet, Backup and tier: four requests, held back by the client's rate limit, so a large point sealed at about one
// chunk a second. Like the API server's own token webhook cache, the broker keeps a positive verdict for a short time;
// a refusal is never kept, and a token or a run that stops counting is refused again at the latest this much later.
const VerdictsFor = 30 * time.Second

// verdicts holds positive verdicts until they expire: token reviews by the token's SHA-256, and the runs a seal may
// write or a fetch may read, by a key that names the account's kind, the data set and the run or point.
type verdicts struct {
	mu      sync.Mutex
	reviews map[[32]byte]review
	runs    map[string]time.Time
}

type review struct {
	namespace, account string
	until              time.Time
}

func (v *verdicts) review(token string, now time.Time) (string, string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	r, ok := v.reviews[sha256.Sum256([]byte(token))]
	if !ok || !now.Before(r.until) {
		return "", "", false
	}
	return r.namespace, r.account, true
}

func (v *verdicts) keepReview(token, namespace, account string, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.reviews == nil {
		v.reviews = map[[32]byte]review{}
	}
	v.prune(now)
	v.reviews[sha256.Sum256([]byte(token))] = review{namespace, account, now.Add(VerdictsFor)}
}

func (v *verdicts) allowed(key string, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	until, ok := v.runs[key]
	return ok && now.Before(until)
}

func (v *verdicts) keepAllowed(key string, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.runs == nil {
		v.runs = map[string]time.Time{}
	}
	v.prune(now)
	v.runs[key] = now.Add(VerdictsFor)
}

// prune drops the expired verdicts, so the maps hold only those of the last VerdictsFor.
func (v *verdicts) prune(now time.Time) {
	for k, r := range v.reviews {
		if !now.Before(r.until) {
			delete(v.reviews, k)
		}
	}
	for k, until := range v.runs {
		if !now.Before(until) {
			delete(v.runs, k)
		}
	}
}
