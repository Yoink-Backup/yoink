package metrics_test

import (
	"bytes"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/metrics"
)

func TestTheTextFormat(t *testing.T) {
	r := &metrics.Registry{}
	g := r.New("yoink_newest_timestamp_seconds", "gauge", "The newest backup.")
	g.Set(map[string]string{"location": "region-a", "dataset": "web-app/db"}, 1.7e9)
	c := r.New("yoink_broker_grants_total", "counter", "Grants.")
	c.Add(map[string]string{"kind": "upload"}, 1)
	c.Add(map[string]string{"kind": "upload"}, 2)
	var out bytes.Buffer
	r.Write(&out)
	want := "# HELP yoink_newest_timestamp_seconds The newest backup.\n# TYPE yoink_newest_timestamp_seconds gauge\n" +
		"yoink_newest_timestamp_seconds{dataset=\"web-app/db\",location=\"region-a\"} 1700000000\n" +
		"# HELP yoink_broker_grants_total Grants.\n# TYPE yoink_broker_grants_total counter\n" +
		"yoink_broker_grants_total{kind=\"upload\"} 3\n"
	if out.String() != want {
		t.Fatalf("\n%s\nwant\n%s", out.String(), want)
	}
	g.Replace(map[string]float64{}, nil)
	if _, ok := g.Value(map[string]string{"location": "region-a", "dataset": "web-app/db"}); ok {
		t.Fatal("a replaced series stays")
	}
}
