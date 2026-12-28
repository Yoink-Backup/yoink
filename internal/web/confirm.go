// A confirmation binds the second call of a two-call action, which changes what a person cannot easily take back, to the
// plan its first call showed. The console signs it and keeps nothing else, so any replica with the same key takes it.
package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// confirmationLifetime is how long a plan's confirmation works.
const confirmationLifetime = 5 * time.Minute

// confirmationKeyBytes is the least length of the key that signs confirmations.
const confirmationKeyBytes = 32

// refusal is why the console does not do what it was asked, with the HTTP status that says so.
type refusal struct {
	code    int
	message string
}

func (r refusal) Error() string { return r.message }

func refuse(code int, message string) error { return refusal{code, message} }

// binding is what a confirmation is bound to.
type binding struct {
	// Action is preserve or recover.
	Action string `json:"action"`
	// User and UID are the caller as the cluster's API server authenticated them.
	User      string `json:"user"`
	UID       string `json:"uid,omitempty"`
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
	Point     string `json:"point"`
}

type confirmation struct {
	binding
	// Class is a preservation's class, which the plan resolved.
	Class string `json:"class,omitempty"`
	// State is the digest of the cluster state the plan was made from.
	State   string `json:"state"`
	Nonce   string `json:"nonce"`
	Expires int64  `json:"expires"`
}

// confirmer issues and redeems confirmations.
type confirmer struct {
	key []byte
	now func() time.Time
	mu  sync.Mutex
	// used are the nonces this process redeemed, until they expire.
	used map[string]int64
}

// newConfirmer signs with key, or with a random key of this process when there is none.
func newConfirmer(key []byte) (*confirmer, error) {
	if len(key) == 0 {
		key = make([]byte, confirmationKeyBytes)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
	}
	if len(key) < confirmationKeyBytes {
		return nil, errors.New("the confirmation key needs at least 32 bytes")
	}
	return &confirmer{key: key, now: time.Now, used: map[string]int64{}}, nil
}

func (c *confirmer) mac(payload []byte) []byte {
	h := hmac.New(sha256.New, c.key)
	h.Write(payload)
	return h.Sum(nil)
}

// issue makes the confirmation of a plan, and says when it expires.
func (c *confirmer) issue(made confirmation) (string, time.Time, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	expires := c.now().Add(confirmationLifetime).UTC().Truncate(time.Second)
	made.Nonce, made.Expires = hex.EncodeToString(nonce), expires.Unix()
	payload, err := json.Marshal(made)
	if err != nil {
		return "", time.Time{}, err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(c.mac(payload)), expires, nil
}

// verify reads a confirmation this console signed, that has not expired or been redeemed here, and that is bound to
// exactly want.
func (c *confirmer) verify(token string, want binding) (confirmation, error) {
	var got confirmation
	enc := base64.RawURLEncoding
	head, tail, ok := strings.Cut(token, ".")
	payload, err := enc.DecodeString(head)
	mac, macErr := enc.DecodeString(tail)
	if !ok || err != nil || macErr != nil || !hmac.Equal(mac, c.mac(payload)) || json.Unmarshal(payload, &got) != nil {
		return got, refuse(http.StatusConflict, "This is no confirmation of this console: it was altered, or issued by a console with another key. Plan again.")
	}
	switch {
	case c.now().Unix() >= got.Expires:
		return got, refuse(http.StatusConflict, "The confirmation has expired. Plan again.")
	case got.Action != want.Action:
		return got, refuse(http.StatusConflict, "The confirmation is of another action. Plan again.")
	case got.User != want.User || got.UID != want.UID:
		return got, refuse(http.StatusForbidden, "The confirmation was given to another caller. Plan again with your own sign-in.")
	case got.binding != want:
		return got, refuse(http.StatusConflict, "The confirmation is of another cluster, data set or point. Plan again.")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, used := c.used[got.Nonce]; used {
		return got, errUsed
	}
	return got, nil
}

var errUsed = refusal{http.StatusConflict, "The confirmation was used already: a confirmation works once. Plan again."}

// redeem marks a verified confirmation used, before anything is written for it.
func (c *confirmer) redeem(got confirmation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now().Unix()
	for nonce, expires := range c.used {
		if expires <= now {
			delete(c.used, nonce)
		}
	}
	if _, used := c.used[got.Nonce]; used {
		return errUsed
	}
	c.used[got.Nonce] = got.Expires
	return nil
}

// digest is the SHA-256 of a plan's state as JSON.
func digest(state any) (string, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
