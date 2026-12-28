package offline

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/retention"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

type policyResource struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"apiVersion"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}
type policyList struct {
	Kind       string           `json:"kind"`
	APIVersion string           `json:"apiVersion"`
	Items      []policyResource `json:"items"`
}

func (l policyList) resolve(kind, name string, spec any, strict bool) error {
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("invalid %s name", kind)
	}
	var raw json.RawMessage
	for _, r := range l.Items {
		if r.Kind != kind || r.Metadata.Name != name {
			continue
		}
		if r.APIVersion != api.Group+"/v1alpha2" || r.Metadata.Namespace != "" || raw != nil || len(r.Spec) == 0 {
			return fmt.Errorf("ambiguous or invalid %s %s", kind, name)
		}
		raw = r.Spec
	}
	if raw == nil {
		return fmt.Errorf("missing %s %s", kind, name)
	}
	if strict {
		return strictjson.Decode(raw, spec)
	}
	return json.Unmarshal(raw, spec)
}

type policyCopy struct {
	Name       string `json:"name"`
	Site       string `json:"siteRef"`
	StoreClass string `json:"storeClass"`
}
type sealJournal struct {
	Version int                `json:"version"`
	DataSet repository.DataSet `json:"dataSet"`
	UID     string             `json:"dataSetUID"`
	Points  []retention.Point  `json:"points"`
}

func readPolicyInput(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("expected a bounded regular input file")
	}
	return store.ReadLimited(f, limit)
}

func (e *Env) planRetention(args []string) error {
	fs := flagset.New("--offline plan-retention", flag.ContinueOnError)
	catalogPath := fs.String("catalog", "", "Kubernetes List of exported tier, plan and strategy resources")
	tierName := fs.String("tier", "", "administrator's BackupTier name")
	journalPath := fs.String("journal", "", "one DataSet's sealed-point journal")
	cluster := fs.String("cluster", "", "expected cluster")
	uid := fs.String("dataset-uid", "", "expected DataSet UID")
	stamp := fs.String("cutoff", "", "policy evaluation cutoff, RFC3339")
	name, rest := positional(fs, args)
	if err := e.parse(fs, rest); err != nil {
		return err
	}
	if fs.NArg() != 0 || name == "" || *catalogPath == "" || *tierName == "" || *journalPath == "" || *uid == "" || *cluster == "" {
		return usageError{errors.New("plan-retention needs a scoped DataSet, tier, catalog, seal journal and cutoff")}
	}
	cutoff, err := time.Parse(time.RFC3339Nano, *stamp)
	if err != nil {
		return usageError{err}
	}
	raw, err := readPolicyInput(*catalogPath, 8<<20)
	if err != nil {
		return err
	}
	var catalog policyList
	if json.Unmarshal(raw, &catalog) != nil || catalog.APIVersion != "v1" || catalog.Kind != "List" || len(catalog.Items) > 4096 {
		return errors.New("expected a Kubernetes v1 List of policy resources")
	}
	var tier struct {
		Plan     string `json:"planRef"`
		Strategy string `json:"retentionRef"`
	}
	if err := catalog.resolve("BackupTier", *tierName, &tier, false); err != nil {
		return err
	}
	var plan struct {
		Copies []policyCopy `json:"copies"`
	}
	if err := catalog.resolve("BackupPlan", tier.Plan, &plan, false); err != nil {
		return err
	}
	copies := map[string]policyCopy{}
	for _, c := range plan.Copies {
		if len(validation.IsDNS1123Label(c.Name)) != 0 || len(validation.IsDNS1123Subdomain(c.Site)) != 0 || c.StoreClass == "" || copies[c.Name].Name != "" {
			return errors.New("invalid or duplicate plan copy")
		}
		copies[c.Name] = c
	}
	var strategy retention.Strategy
	if err := catalog.resolve("RetentionStrategy", tier.Strategy, &strategy, true); err != nil {
		return err
	}
	for _, w := range strategy.Windows {
		for _, n := range w.Copies {
			if _, ok := copies[n]; !ok {
				return fmt.Errorf("retention strategy names unknown plan copy %q", n)
			}
		}
	}
	ledger, err := readPolicyInput(*journalPath, 32<<20)
	if err != nil {
		return err
	}
	var journal sealJournal
	if err := strictjson.Decode(ledger, &journal); err != nil {
		return err
	}
	if journal.Version != 1 || journal.DataSet.Validate() != nil || journal.DataSet.String() != name || journal.DataSet.Cluster != *cluster || journal.UID != *uid || journal.Points == nil {
		return errors.New("seal journal differs from requested DataSet identity or format")
	}
	decisions, err := retention.Evaluate(strategy, journal.Points, cutoff)
	if err != nil {
		return err
	}
	type placement struct {
		retention.WindowDecision
		Site       string `json:"siteRef"`
		StoreClass string `json:"storeClass"`
	}
	rows := make([]placement, 0, len(decisions))
	conflicts := 0
	for _, d := range decisions {
		c := copies[d.Copy]
		rows = append(rows, placement{d, c.Site, c.StoreClass})
		if d.CeilingConflict || d.MissedBeforeSeal {
			conflicts++
		}
	}
	result := struct {
		DataSet       repository.DataSet `json:"dataSet"`
		UID           string             `json:"dataSetUID"`
		Cutoff        time.Time          `json:"cutoff"`
		Tier          string             `json:"tier"`
		Plan          string             `json:"plan"`
		Strategy      string             `json:"strategy"`
		CatalogDigest string             `json:"catalogSHA256"`
		JournalDigest string             `json:"journalSHA256"`
		Placements    []placement        `json:"placements"`
	}{journal.DataSet, journal.UID, cutoff.UTC(), *tierName, tier.Plan, tier.Strategy, fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), fmt.Sprintf("sha256:%x", sha256.Sum256(ledger)), rows}
	if err := terminal.JSON(e.Out).Encode(result); err != nil {
		return err
	}
	if conflicts != 0 {
		return fmt.Errorf("%d retention windows conflict with disposal or elapsed before seal", conflicts)
	}
	return nil
}
