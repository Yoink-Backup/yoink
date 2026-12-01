// Package metrics serves the platform's few metrics in Prometheus's text format, with the standard library only. A
// series' labels never carry an object key, a URL or data: data sets, locations, repositories and kinds of finding only.
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Family is one metric: its name, help, type and its series by label set.
type Family struct {
	Name, Help, Type string
	mu               sync.Mutex
	series           map[string]float64
}

// Registry holds the families a process serves.
type Registry struct {
	mu       sync.Mutex
	families []*Family
}

// New registers a family of type gauge or counter.
func (r *Registry) New(name, kind, help string) *Family {
	f := &Family{Name: name, Help: help, Type: kind, series: map[string]float64{}}
	r.mu.Lock()
	r.families = append(r.families, f)
	r.mu.Unlock()
	return f
}

func key(labels map[string]string) string {
	names := make([]string, 0, len(labels))
	for n := range labels {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, n+"="+strconv.Quote(labels[n]))
	}
	return strings.Join(parts, ",")
}

// Set sets a series.
func (f *Family) Set(labels map[string]string, v float64) {
	f.mu.Lock()
	f.series[key(labels)] = v
	f.mu.Unlock()
}

// Add adds to a series.
func (f *Family) Add(labels map[string]string, v float64) {
	f.mu.Lock()
	f.series[key(labels)] += v
	f.mu.Unlock()
}

// Replace drops every series and sets these: a measurement that no longer finds a data set no longer serves it.
func (f *Family) Replace(values map[string]float64, labelSets map[string]map[string]string) {
	f.mu.Lock()
	f.series = map[string]float64{}
	for id, v := range values {
		f.series[key(labelSets[id])] = v
	}
	f.mu.Unlock()
}

// Value reads a series, for tests.
func (f *Family) Value(labels map[string]string) (float64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.series[key(labels)]
	return v, ok
}

// Write serves every family in the text format.
func (r *Registry) Write(w io.Writer) {
	r.mu.Lock()
	families := append([]*Family(nil), r.families...)
	r.mu.Unlock()
	for _, f := range families {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.Name, f.Help, f.Name, f.Type)
		f.mu.Lock()
		keys := make([]string, 0, len(f.series))
		for k := range f.series {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if k == "" {
				fmt.Fprintf(w, "%s %s\n", f.Name, strconv.FormatFloat(f.series[k], 'f', -1, 64))
			} else {
				fmt.Fprintf(w, "%s{%s} %s\n", f.Name, k, strconv.FormatFloat(f.series[k], 'f', -1, 64))
			}
		}
		f.mu.Unlock()
	}
}

// Handler serves the registry at /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		r.Write(w)
	})
}
