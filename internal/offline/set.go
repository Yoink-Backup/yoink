package offline

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/flagset"
)

type recoverySet struct {
	Version   int               `json:"version"`
	ID        string            `json:"id"`
	KitSHA256 string            `json:"kitSHA256,omitempty"`
	Evidence  string            `json:"evidenceSHA256"`
	Members   []repositoryPoint `json:"members"`
}

func readSet(path, id, evidence string, keys []ed25519.PublicKey, expected []string, selection string) (recoverySet, error) {
	var set recoverySet
	data, err := dsse.ReadWithKeys(path, "application/vnd.yoink.repository-point-set.v1+json", keys)
	if err != nil {
		return set, err
	}
	if err := matchSelectedPoint(data, selection); err != nil {
		return set, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&set); err != nil {
		return set, err
	}
	if decoder.Decode(new(any)) != io.EOF || set.Version != 1 || id == "" || set.ID != id || len(set.Members) == 0 || len(set.Members) > 128 || len(set.Members) != len(expected) {
		return set, errors.New("signed set identity or member count differs from request")
	}
	members := make(map[string]bool, len(expected))
	for _, ref := range expected {
		members[ref] = true
	}
	for _, member := range set.Members {
		if err := member.validate(); err != nil {
			return set, err
		}
		key := strings.TrimSuffix(member.DataSet.Prefix(), "/")
		if !members[key] {
			return set, errors.New("duplicate or unexpected signed set member")
		}
		delete(members, key)
	}
	f, err := os.Open(evidence)
	if err != nil {
		return set, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return set, err
	}
	const maxEvidence = 16 << 20
	if !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > maxEvidence {
		return set, errors.New("consistency evidence needs a nonempty regular file of at most 16 MiB")
	}
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(f, maxEvidence+1))
	if err != nil {
		return set, err
	}
	if n != st.Size() || fmt.Sprintf("sha256:%x", sum.Sum(nil)) != set.Evidence {
		return set, errors.New("consistency evidence differs from the signed set")
	}
	return set, nil
}

func (e *Env) restoreSet(ctx context.Context, args []string) error {
	fs := flagset.New("--offline restore-set", flag.ContinueOnError)
	var stores storeOptions
	stores.flags(fs)
	stores.dataSiteFlag(fs)
	var kit kitOptions
	kit.flags(fs)
	var keys, members, ids stringList
	fs.Var(&keys, "set-key", "independently trusted set authority PEM")
	fs.Var(&members, "member", "expected cluster/namespace/DataSet, repeat for every member")
	fs.Var(&ids, "identity", "escrow identity file, repeat for separate recovery scopes")
	file := fs.String("set", "", "signed set envelope")
	selected := pointPinFlags(fs)
	setID := fs.String("set-id", "", "expected coordinated set ID")
	evidence := fs.String("evidence", "", "opaque consistency receipt referenced by the signer")
	dest := fs.String("to", "", "existing private parent on encrypted recovery storage")
	if err := e.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *file == "" || *setID == "" || *evidence == "" || len(keys) == 0 || len(members) == 0 || *dest == "" || !stores.present() {
		return usageError{errors.New("restore-set needs a signed set and keys, expected ID and members, consistency evidence, recovery stores and an output parent")}
	}
	if selected.siteRequired && stores.dataSite == "" {
		return usageError{errors.New("a restore test selection needs its --data-site")}
	}
	if _, err := selected.resolveRequest(); err != nil {
		return err
	}
	setKeys, err := dsse.TrustKeys(keys)
	if err != nil {
		return err
	}
	set, err := readSet(*file, *setID, *evidence, setKeys, members, selected.id)
	if err != nil {
		return err
	}
	// Compare the entire configured trust rings, even when an envelope has
	// several valid signatures. Both verifiers use these exact parsed bytes.
	var kitKeys []ed25519.PublicKey
	if len(kit.keys) > 0 {
		kitKeys, err = dsse.TrustKeys(kit.keys)
		if err != nil {
			return err
		}
		for _, setKey := range setKeys {
			for _, kitKey := range kitKeys {
				if bytes.Equal(setKey, kitKey) {
					return errors.New("recovery authorities have overlapping trust keys")
				}
			}
		}
	}
	k, raw, err := kit.read(set.KitSHA256, kitKeys)
	if err != nil {
		return err
	}
	return e.publishSet(ctx, *dest, set, stores, ids, k, raw, kit)
}

func (e *Env) publishSet(ctx context.Context, parent string, set recoverySet, stores storeOptions, escrowFiles []string, kit *recoveryKit, rawKit []byte, options kitOptions) (err error) {
	base, err := os.MkdirTemp(parent, "yoink-set-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(base))
		}
	}()
	work := filepath.Join(base, "partial")
	if err := os.Mkdir(work, 0700); err != nil {
		return err
	}
	if kit != nil {
		if err := kit.stage(ctx, filepath.Join(work, "kit"), options, rawKit, e.Err); err != nil {
			return err
		}
	}
	sites, err := e.sites(stores)
	if err != nil {
		return err
	}
	if len(escrowFiles) == 0 {
		escrowFiles = []string{""}
	}
	identities := map[string]*age.X25519Identity{}
	for _, f := range escrowFiles {
		id, err := e.escrow(f)
		if err != nil {
			return err
		}
		identities[id.Recipient().String()] = id
	}
	// Native next-step messages concern individual members. Publish a path only once every member verifies.
	silent := *e
	silent.Out = io.Discard
	for i, member := range set.Members {
		p, err := e.readAttested(ctx, sites, member)
		if err != nil {
			return fmt.Errorf("member %s: %w", member.DataSet.Prefix(), err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var id *age.X25519Identity
		for _, recipient := range p.manifest.Recipients {
			if id = identities[recipient]; id != nil {
				break
			}
		}
		if id == nil {
			return fmt.Errorf("no supplied escrow identity matches member %s", p.manifest.DataSet.Prefix())
		}
		dir := filepath.Join(work, fmt.Sprintf("%03d", i+1))
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err := silent.restoreCopy(ctx, p.copies[0], p, dir, id); err != nil {
			return fmt.Errorf("member %s: %w", p.manifest.DataSet.Prefix(), err)
		}
	}
	raw, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, "members.json"), raw, 0600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ready := filepath.Join(base, "ready")
	if err := os.Rename(work, ready); err != nil {
		return err
	}
	fmt.Fprintln(e.Out, ready)
	return nil
}
