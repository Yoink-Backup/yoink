package web

import (
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// LogExplore configures a browser link to the operator's Grafana Loki data source.
type LogExplore struct {
	Origin     string `json:"origin"`
	DataSource string `json:"dataSource"`
}

func (l *LogExplore) validate() error {
	if l == nil {
		return nil
	}
	u, err := url.Parse(l.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || l.Origin != "https://"+u.Host || l.DataSource == "" {
		return errors.New("logExplore needs an HTTPS origin and a Loki data source UID")
	}
	return nil
}

// link opens a run's logs in Grafana: its Pods' (or those its Job's name would give them) in its cluster and namespace,
// over its time.
func (l *LogExplore) link(page *runPage, logs []archive.StepLog) string {
	run := page.Run
	if l == nil || run.Started.IsZero() {
		return ""
	}
	known := make(map[string]bool)
	for _, phase := range page.Phases {
		for _, step := range phase.Steps {
			for _, a := range step.Attempts {
				known[a.Pod] = true
			}
		}
	}
	for _, log := range logs {
		known[log.Spec.Pod] = true
	}
	delete(known, "")
	pods := slices.Sorted(maps.Keys(known))
	var selector string
	switch len(pods) {
	case 0:
		// Kubernetes can truncate the Job name when generating Pod names. An
		// ambiguous prefix could return a different Job's logs.
		if len(run.Name) > 57 {
			return ""
		}
		selector = "pod=~" + strconv.Quote(regexp.QuoteMeta(run.Name)+"-[a-z0-9]{5}")
	case 1:
		selector = "pod=" + strconv.Quote(pods[0])
	default:
		alternatives := make([]string, len(pods))
		for i, p := range pods {
			alternatives[i] = regexp.QuoteMeta(p)
		}
		selector = "pod=~" + strconv.Quote(strings.Join(alternatives, "|"))
	}
	expr := "{cluster_name=" + strconv.Quote(run.Cluster) + ",namespace=" + strconv.Quote(run.Namespace) + "," + selector
	end := "now"
	if !run.Finished.IsZero() {
		end = strconv.FormatInt(run.Finished.Add(time.Minute).UnixMilli(), 10)
	}
	return l.explore(expr+"}", strconv.FormatInt(run.Started.Add(-time.Minute).UnixMilli(), 10), end)
}

func (l LogExplore) history(cluster string, ds statusview.DataSet, now time.Time) string {
	start := "now-24h"
	if ds.Created.After(now.Add(-24 * time.Hour)) {
		start = strconv.FormatInt(ds.Created.UnixMilli(), 10)
	}
	expr := "{cluster_name=" + strconv.Quote(cluster) + ",namespace=" + strconv.Quote(ds.Namespace) + `,container=~"backup|test|restore|record"} | json | __error__="" | dataSet=` + strconv.Quote(ds.Name) + ` | msg=~"backup written|restore test|restore|switch recorded"`
	return l.explore(expr, start, "now")
}

func (l LogExplore) explore(expr, start, end string) string {
	pane := map[string]any{
		"datasource": l.DataSource,
		"queries":    []map[string]any{{"refId": "A", "datasource": map[string]string{"type": "loki", "uid": l.DataSource}, "expr": expr, "queryType": "range"}},
		"range":      map[string]string{"from": start, "to": end},
	}
	encoded, _ := json.Marshal(map[string]any{"run": pane})
	return l.Origin + "/explore?" + url.Values{"schemaVersion": {"1"}, "panes": {string(encoded)}}.Encode()
}
