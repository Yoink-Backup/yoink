package repository

import (
	"fmt"
	"regexp"
)

// Chain bounds a delta point of a chained procedure (BackupProcedure spec.chain): where it starts, which is where the
// point before it ends, and where it ends. The seal records both in the manifest's checks (ChainFromCheck,
// ChainToCheck), so a chain can be followed from the manifests alone, before anything is decrypted. A first point
// starts at the empty word.
type Chain struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// The manifest's checks that hold a delta point's chain.
const (
	ChainFromCheck = "chain/from"
	ChainToCheck   = "chain/to"
)

// chainWord is what a chain bound may be: a short word, such as a time or a sequence number, never data.
var chainWord = regexp.MustCompile(`^[A-Za-z0-9:._+-]{0,64}$`)

// Validate checks that both bounds are short words and the end is set.
func (c Chain) Validate() error {
	if !chainWord.MatchString(c.From) || !chainWord.MatchString(c.To) || c.To == "" {
		return fmt.Errorf("a chain's bounds are words of up to 64 letters, digits and :._+- and it has an end")
	}
	return nil
}

// ChainOf is the chain a manifest records, if it records one.
func ChainOf(m *Manifest) (Chain, bool) {
	to, ok := m.Checks[ChainToCheck]
	if !ok {
		return Chain{}, false
	}
	return Chain{From: m.Checks[ChainFromCheck], To: to}, true
}
