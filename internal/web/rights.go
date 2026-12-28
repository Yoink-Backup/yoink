package web

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
)

// Jobs is whether the console starts runs with the person's identity (Enabled), the HTTPS origin its browser forms come
// from (Origin), and which group holds each right its actions need (Holders).
type Jobs struct {
	Enabled bool
	Origin  string
	Holders RightHolders
	// ConfirmationKey signs the confirmations of the actions of two calls; a random one of this process when empty,
	// which no other replica takes.
	ConfirmationKey []byte
}

// RightHolders maps a right an action needs, as "<verb> <resource>[.<group>]" (kubectl auth can-i's words), to the
// group that holds it.
type RightHolders map[string]string

// ReadRightHolders reads the platform's map of rights to groups; a missing file is an empty map: forms then say that
// the console is not told who holds a right.
func ReadRightHolders(path string) (RightHolders, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return RightHolders{}, nil
	}
	if err != nil {
		return nil, err
	}
	holders := RightHolders{}
	if err := json.Unmarshal(raw, &holders); err != nil {
		return nil, errors.New(path + ": " + err.Error())
	}
	return holders, nil
}
