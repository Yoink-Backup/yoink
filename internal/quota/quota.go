// Package quota resolves the storage quotas of the backup platform: which limits apply to a data set, how much each
// holds against, and which one binds.
//
// A quota limits stored bytes: what the platform's own repositories hold, all copies at all sites, compressed and
// encrypted. It never counts points the platform did not make (an External data set's), whose storage it does not
// control. There are three levels: the cluster, a namespace and a single data set. No quota at a level means no limit
// there. Every quota that applies to a data set applies at once, so the limit that takes effect is the most
// restrictive one: the quota with the least room left. Room, not the limit's size, decides: a namespace's 100 GiB of
// which 95 are used binds before a data set's own 20 GiB of which 5 are used.
//
// The repositories lock every object, so nothing over a quota can be removed early. A quota therefore never deletes
// and by default never stops a backup: it warns at Warning of its limit and is Exceeded at the limit. Only a quota
// whose enforcement is Refuse refuses new captures in its scope while it is exceeded.
package quota

import (
	"cmp"
	"maps"
	"slices"
)

// The levels of a quota, from the widest scope to the narrowest.
const (
	Cluster   = "Cluster"
	Namespace = "Namespace"
	DataSet   = "DataSet"
)

// The enforcements of a quota: Warn only reports, Refuse also refuses new captures while the quota is exceeded.
const (
	Warn   = "Warn"
	Refuse = "Refuse"
)

// The states of a scope against its limit.
const (
	Ok       = "Ok"
	Warning  = "Warning"
	Exceeded = "Exceeded"
)

// Warn when at most one fifth of the limit remains.
const warningRoomDivisor = 5

// WarnAt is the part of its limit from which a scope is in state Warning.
const WarnAt = 1 - 1.0/warningRoomDivisor

// Quota is one declared limit. A Cluster quota counts every data set; a Namespace quota applies to each namespace of
// Namespaces on its own, to every namespace when it names none; a DataSet quota is the data set's own (Usage.Own).
type Quota struct {
	Name        string // the BackupQuota's name
	Level       string
	Namespaces  []string
	LimitBytes  int64
	Enforcement string
}

// Usage is what the repositories hold of one data set.
type Usage struct {
	Namespace, Name string
	StoredBytes     int64
	ProjectedBytes  int64
	// External marks a data set whose points the platform did not make: its bytes count toward no quota, and no quota
	// applies to it.
	External bool
	// Own is the data set's own quota, nil for none; only its limit and enforcement are read.
	Own *Quota
}

// Scope is one quota applied to one scope: the cluster, one namespace or one data set.
type Scope struct {
	Level       string
	Quota       string // the BackupQuota's name; empty at the DataSet level
	Namespace   string // empty at the Cluster level
	DataSet     string // only at the DataSet level
	LimitBytes  int64
	Enforcement string
	// UsedBytes and ProjectedBytes are the scope's data sets' stored and projected bytes; DataSets is how many count.
	UsedBytes      int64
	ProjectedBytes int64
	DataSets       int
	State          string
}

// Refusing reports whether the scope refuses new captures: its quota's enforcement is Refuse and it is exceeded.
func (s Scope) Refusing() bool { return s.Enforcement == Refuse && s.State == Exceeded }

// Room is how many bytes the scope may still grow by; negative once it is over its limit.
func (s Scope) Room() int64 { return s.LimitBytes - s.UsedBytes }

// Applied is what applies to one data set: per level the most restrictive scope, widest level first, the one that
// binds among them, and the scopes that refuse its captures.
type Applied struct {
	Scopes []Scope
	// Binding is the index in Scopes of the scope with the least room; -1 when no quota applies (unlimited).
	Binding int
	// Refusing are the scopes that refuse the data set's new captures, among all that apply, not only the listed.
	Refusing []Scope
}

// Result is a resolution: every scope, and what applies to each data set (by namespace/name).
type Result struct {
	Scopes   []Scope
	DataSets map[string]Applied
}

// state is a scope's state from its use of its limit.
func state(used, limit int64) string {
	switch {
	case used >= limit:
		return Exceeded
	case used >= limit-limit/warningRoomDivisor:
		return Warning
	}
	return Ok
}

// rank orders the levels, widest first.
func rank(level string) int { return slices.Index([]string{Cluster, Namespace, DataSet}, level) }

// tighter reports whether a leaves less room than b; with equal room the quota that refuses, then the narrower level.
func tighter(a, b Scope) bool {
	return cmp.Or(cmp.Compare(a.Room(), b.Room()), cmp.Compare(boolRank(b.Enforcement == Refuse), boolRank(a.Enforcement == Refuse)),
		cmp.Compare(rank(b.Level), rank(a.Level)), cmp.Compare(a.Quota, b.Quota)) < 0
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Resolve applies the quotas to the data sets' usage.
func Resolve(quotas []Quota, usage []Usage) Result {
	var cluster Scope // the cluster's totals
	namespaces := map[string]*Scope{}
	for _, u := range usage {
		if u.External {
			continue
		}
		cluster.UsedBytes, cluster.ProjectedBytes, cluster.DataSets = cluster.UsedBytes+u.StoredBytes, cluster.ProjectedBytes+u.ProjectedBytes, cluster.DataSets+1
		n := namespaces[u.Namespace]
		if n == nil {
			n = &Scope{}
			namespaces[u.Namespace] = n
		}
		n.UsedBytes, n.ProjectedBytes, n.DataSets = n.UsedBytes+u.StoredBytes, n.ProjectedBytes+u.ProjectedBytes, n.DataSets+1
	}
	scope := func(q Quota, totals Scope) Scope {
		totals.Level, totals.Quota, totals.LimitBytes = q.Level, q.Name, q.LimitBytes
		totals.Enforcement = cmp.Or(q.Enforcement, Warn)
		totals.State = state(totals.UsedBytes, totals.LimitBytes)
		return totals
	}
	out := Result{DataSets: map[string]Applied{}}
	byCluster := []Scope{}
	byNamespace := map[string][]Scope{}
	for _, q := range quotas {
		switch q.Level {
		case Cluster:
			byCluster = append(byCluster, scope(q, cluster))
		case Namespace:
			names := q.Namespaces
			if len(names) == 0 {
				names = slices.Sorted(maps.Keys(namespaces))
			}
			for _, ns := range slices.Compact(slices.Sorted(slices.Values(names))) {
				totals := Scope{Namespace: ns}
				if n := namespaces[ns]; n != nil {
					totals.UsedBytes, totals.ProjectedBytes, totals.DataSets = n.UsedBytes, n.ProjectedBytes, n.DataSets
				}
				byNamespace[ns] = append(byNamespace[ns], scope(q, totals))
			}
		}
	}
	out.Scopes = append(out.Scopes, byCluster...)
	for _, ns := range slices.Sorted(maps.Keys(byNamespace)) {
		out.Scopes = append(out.Scopes, byNamespace[ns]...)
	}
	for _, u := range usage {
		if u.External {
			continue
		}
		applied := Applied{Binding: -1}
		add := func(scopes []Scope) {
			if len(scopes) == 0 {
				return
			}
			tightest := scopes[0]
			for _, s := range scopes {
				if s.Refusing() {
					applied.Refusing = append(applied.Refusing, s)
				}
				if tighter(s, tightest) {
					tightest = s
				}
			}
			applied.Scopes = append(applied.Scopes, tightest)
		}
		add(byCluster)
		add(byNamespace[u.Namespace])
		if u.Own != nil {
			own := scope(Quota{Level: DataSet, LimitBytes: u.Own.LimitBytes, Enforcement: u.Own.Enforcement},
				Scope{Namespace: u.Namespace, DataSet: u.Name, UsedBytes: u.StoredBytes, ProjectedBytes: u.ProjectedBytes, DataSets: 1})
			out.Scopes = append(out.Scopes, own)
			add([]Scope{own})
		}
		for i, s := range applied.Scopes {
			if applied.Binding < 0 || tighter(s, applied.Scopes[applied.Binding]) {
				applied.Binding = i
			}
		}
		out.DataSets[u.Namespace+"/"+u.Name] = applied
	}
	return out
}

// RefusedNamespaces are the scopes that refuse the enrollment of a new data set: the cluster's (under the key "") and
// each namespace's, the first refusing scope of each.
func (r Result) RefusedNamespaces() map[string]Scope {
	out := map[string]Scope{}
	for _, s := range r.Scopes {
		if s.Level == DataSet || !s.Refusing() {
			continue
		}
		if _, have := out[s.Namespace]; !have {
			out[s.Namespace] = s
		}
	}
	return out
}
