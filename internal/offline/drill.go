package offline

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/Yoink-Backup/yoink/internal/drill"
	"github.com/Yoink-Backup/yoink/internal/dsse"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

const historyPurpose = "application/vnd.yoink.drill-history.v1+json"

type historyReceipt struct {
	Version       int                `json:"version"`
	DataSet       repository.DataSet `json:"dataSet"`
	UID           string             `json:"dataSetUID"`
	Cutoff        time.Time          `json:"cutoff"`
	WindowStart   time.Time          `json:"windowStart"`
	MaxCaptureGap string             `json:"maxCaptureGap"`
	RestoreBudget string             `json:"restoreBudget"`
	Size          int64              `json:"historySize"`
	Digest        string             `json:"historySHA256"`
}

func readHistory(path string, receipt historyReceipt) ([]drill.Point, error) {
	var points []drill.Point
	if err := readSignedJSONFile(path, receipt.Size, receipt.Digest, &points); err != nil {
		return nil, err
	}
	if points == nil {
		return nil, errors.New("history must contain an array of sealed point expectations")
	}
	for _, p := range points {
		if !kitDigest.MatchString(p.ID) {
			return nil, errors.New("point ID must pin exact signed point or set payload bytes")
		}
		for _, c := range p.Copies {
			if !signingRegion.MatchString(c.Site) {
				return nil, errors.New("invalid inventory site ID in history")
			}
		}
	}
	return points, nil
}

func readHistoryReceipt(path string, keys []string) (historyReceipt, error) {
	var r historyReceipt
	raw, err := dsse.Read(path, historyPurpose, keys)
	if err != nil {
		return r, err
	}
	if err := strictjson.Decode(raw, &r); err != nil {
		return r, err
	}
	if r.Version != 1 || r.DataSet.Validate() != nil || r.UID == "" || r.Cutoff.IsZero() || r.WindowStart.IsZero() || !r.WindowStart.Before(r.Cutoff) {
		return r, errors.New("invalid DataSet history receipt")
	}
	return r, nil
}

func (e *Env) planDrill(args []string) error {
	fs := flagset.New("--offline plan-drill", flag.ContinueOnError)
	var keys, selectors stringList
	fs.Var(&keys, "history-key", "independent history authority PEM (repeatable)")
	fs.Var(&selectors, "select", "latest or oldest, repeat for both")
	history := fs.String("history", "", "frozen expected placement history")
	receipt := fs.String("receipt", "", "signed history receipt")
	uid := fs.String("dataset-uid", "", "expected DataSet UID at the cutoff")
	cluster := fs.String("cluster", "", "expected source cluster")
	stamp := fs.String("cutoff", "", "scheduled UTC cutoff, RFC3339")
	target, rest := positional(fs, args)
	if err := e.parse(fs, rest); err != nil {
		return err
	}
	if fs.NArg() != 0 || target == "" || *cluster == "" || *uid == "" || *history == "" || *receipt == "" || len(keys) == 0 || len(selectors) == 0 {
		return usageError{errors.New("plan-drill needs a scoped DataSet, cutoff, history and receipt, key and selector")}
	}
	cutoff, err := time.Parse(time.RFC3339, *stamp)
	if err != nil {
		return usageError{err}
	}
	r, err := readHistoryReceipt(*receipt, keys)
	if err != nil {
		return err
	}
	if r.DataSet.Cluster != *cluster || r.DataSet.String() != target || r.UID != *uid || !r.Cutoff.Equal(cutoff) {
		return errors.New("history receipt differs from requested DataSet identity or cutoff")
	}
	points, err := readHistory(*history, r)
	if err != nil {
		return err
	}
	maxGap, err := time.ParseDuration(r.MaxCaptureGap)
	if err != nil {
		return err
	}
	budget, err := time.ParseDuration(r.RestoreBudget)
	if err != nil {
		return err
	}
	plan, err := drill.Select(points, r.WindowStart, r.Cutoff, maxGap, budget, selectors)
	if err != nil {
		return err
	}
	result := struct {
		historyReceipt
		drill.Plan
	}{r, plan}
	if err := terminal.JSON(e.Out).Encode(result); err != nil {
		return err
	}
	if len(plan.Gaps) > 0 {
		return errors.New("expected online recovery history has uncovered intervals")
	}
	for _, t := range plan.Targets {
		if t.Missed {
			return errors.New("a selected site is past its latest safe start")
		}
	}
	return nil
}

// A manual recovery can use all sites. A scheduled restore test must stay on its selected site.
type pointPin struct {
	files        requestFiles
	id           string
	siteRequired bool
}

func pointPinFlags(fs *flag.FlagSet) *pointPin {
	p := new(pointPin)
	p.files.flags(fs)
	set := func(requireSite bool) func(string) error {
		return func(value string) error {
			if p.id != "" || !kitDigest.MatchString(value) {
				return errors.New("supply exactly one sha256 digest for the selected point or set")
			}
			p.id, p.siteRequired = value, requireSite
			return nil
		}
	}
	fs.Func("point-id", "immutable signed point or set payload ID requested for recovery", set(false))
	fs.Func("selection-digest", "signed payload digest pinned by plan-drill (requires --data-site)", set(true))
	return p
}

// Compare the authenticated bytes before touching any store or credential. Signing-key
// rotation changes the envelope, not the payload digest selected at the original cutoff.
func matchSelectedPoint(raw []byte, selection string) error {
	if selection != "" && selection != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		return errors.New("authenticated recovery point differs from the selected digest")
	}
	return nil
}
