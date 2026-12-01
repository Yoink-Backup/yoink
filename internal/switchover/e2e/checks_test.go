package e2e_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// The checks of the design's end-to-end table (docs/switchover.md "Never fight configuration management"), each from
// the evidence the clusters and the outside world leave: the audit logs, the managers' status, PostgreSQL's statement
// log and the DNS server's update log. Each returns its violations, one line each.

// stampLabel is the label the rig's policy stamps every object a restore creates with, the run's ID its value.
const stampLabel = "yoink-backup.org/switchover"

// notCaptured are the resources whose writes no check counts: what a cluster-state point never holds (its
// DEFAULT_EXCLUDE) and what controllers make again from other objects.
var notCaptured = map[string]bool{
	"core/pods": true, "core/nodes": true, "core/endpoints": true, "discovery.k8s.io/endpointslices": true, "batch/jobs": true,
	"apps/controllerrevisions": true, "apps/replicasets": true, "core/events": true, "events.k8s.io/events": true,
	"coordination.k8s.io/leases": true, "storage.k8s.io/csinodes": true, "storage.k8s.io/volumeattachments": true,
	"certificates.k8s.io/certificatesigningrequests": true, "core/bindings": true, "networking.k8s.io/ipaddresses": true,
}

// resourceOf is the event's resource, <group>/<resource>, "core" for the core group.
func resourceOf(e auditEvent) string {
	group := e.ObjectRef.APIGroup
	if group == "" {
		group = "core"
	}
	return group + "/" + e.ObjectRef.Resource
}

// counted says whether an event is a change of an object a point holds: not a write of a subresource (a status, a
// token, a binding), a review or a write of a resource no point holds.
func counted(e auditEvent) bool {
	reviews := e.ObjectRef.APIGroup == "authentication.k8s.io" || e.ObjectRef.APIGroup == "authorization.k8s.io"
	return e.ObjectRef.Subresource == "" && !reviews && !notCaptured[resourceOf(e)]
}

// stamped are the objects of the cluster that carry the run's stamp, as audit references.
func (c *cluster) stamped(run string) map[string]bool {
	c.l.t.Helper()
	resources := strings.Fields(c.kubectl("", "api-resources", "--verbs=list", "--output=name"))
	var list struct {
		Items []struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
			Metadata   struct {
				Namespace string `json:"namespace"`
				Name      string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	out := map[string]bool{}
	for _, r := range resources {
		if notCaptured[coreResource(r)] {
			continue
		}
		c.getJSON(&list, r, "--all-namespaces", "--selector", stampLabel+"="+run)
		for _, o := range list.Items {
			out[coreResource(r)+" "+o.Metadata.Namespace+"/"+o.Metadata.Name] = true
		}
	}
	return out
}

// coreResource turns kubectl's <resource>.<group> into <group>/<resource>, "core" for the core group.
func coreResource(name string) string {
	resource, group, ok := strings.Cut(name, ".")
	if !ok {
		group = "core"
	}
	return group + "/" + resource
}

// untouchedStamps: no object the run stamped was updated or deleted by any identity but the run's since the time.
func untouchedStamps(c *cluster, run string, since time.Time) []string {
	stamped := c.stamped(run)
	if len(stamped) == 0 {
		return []string{c.name + ": the run stamped no object"}
	}
	var out []string
	for _, e := range c.audit(since) {
		if !counted(e) || e.Verb == "create" || !stamped[e.ref()] || e.User.Username == runUser {
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s %s by %s at %s", c.name, e.Verb, e.ref(), e.User.Username, e.StageTimestamp.Format(time.RFC3339)))
	}
	return out
}

// noFights: no object was written alternately by two identities since the time, which shows as A, B, A among the
// writers of one object (consecutive writes of one writer count once).
func noFights(c *cluster, since time.Time) []string {
	return fights(c.name, c.audit(since))
}

// fights are the objects the writes, oldest first, wrote alternately by two identities, with their writers.
func fights(cluster string, writes []auditEvent) []string {
	writers := map[string][]string{}
	for _, e := range writes {
		if !counted(e) || (e.Verb != "update" && e.Verb != "patch") {
			continue
		}
		w := writers[e.ref()]
		if len(w) == 0 || w[len(w)-1] != e.User.Username {
			writers[e.ref()] = append(w, e.User.Username)
		}
	}
	var out []string
	for ref, w := range writers {
		for i := 2; i < len(w); i++ {
			if slices.Contains(w[:i-1], w[i]) {
				out = append(out, fmt.Sprintf("%s: %s written by %s", cluster, ref, strings.Join(w, ", ")))
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// provisioned is when the run's provision phase ended: the target is built by then, and the run's provision steps
// only wait for that; its writes before are the target's own convergence. The run's start when it has no provision.
func provisioned(j *switchover.Journal) time.Time {
	end := j.Started
	for _, p := range j.Phases {
		if p.Name != "provision" {
			continue
		}
		for _, s := range p.Steps {
			for _, a := range s.Attempts {
				if a.Ended != nil && a.Ended.After(end) {
					end = *a.Ended
				}
			}
		}
	}
	return end
}

// untouchedBy: the identity wrote nothing in the cluster since the time.
func untouchedBy(c *cluster, user string, since time.Time) []string {
	var out []string
	for _, e := range c.audit(since) {
		if e.User.Username == user && counted(e) {
			out = append(out, fmt.Sprintf("%s: %s %s by %s", c.name, e.Verb, e.ref(), user))
		}
	}
	return out
}

// managersClean: every Argo CD Application is synced and healthy, would prune nothing and shares no resource.
func managersClean(c *cluster) []string {
	var out []string
	apps := c.applications()
	if len(apps) == 0 {
		return []string{c.name + ": no Application"}
	}
	for _, a := range apps {
		if a.Status.Sync.Status != "Synced" || a.Status.Health.Status != "Healthy" {
			out = append(out, fmt.Sprintf("%s: Application %s is %s and %s", c.name, a.Metadata.Name, a.Status.Sync.Status, a.Status.Health.Status))
		}
		for _, r := range a.Status.Resources {
			if r.RequiresPruning {
				out = append(out, fmt.Sprintf("%s: Application %s would prune %s/%s %s/%s", c.name, a.Metadata.Name, r.Group, r.Kind, r.Namespace, r.Name))
			}
		}
		for _, cond := range a.Status.Conditions {
			if cond.Type == "SharedResourceWarning" || strings.HasSuffix(cond.Type, "Error") {
				out = append(out, fmt.Sprintf("%s: Application %s: %s: %s", c.name, a.Metadata.Name, cond.Type, cond.Message))
			}
		}
	}
	return out
}

// sqlObject is a statement's kind of object and its name: CREATE DATABASE "x", ALTER ROLE "x" ...
var sqlObject = regexp.MustCompile(`(?i)^\s*(CREATE|ALTER|DROP)\s+(DATABASE|ROLE|USER)\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?"?([A-Za-z0-9_]+)"?`)

// externalWrites are PostgreSQL's schema changes of databases and roles by clients other than the test, by
// "<DATABASE|ROLE> <name>": each change's verb, "(refused)" after it when PostgreSQL refused it, and client.
func externalWrites(ddl []ddlStatement, clients map[string]string) map[string][]string {
	out := map[string][]string{}
	for _, s := range ddl {
		m := sqlObject.FindStringSubmatch(s.SQL)
		who, ok := clients[s.Client]
		if m == nil || !ok {
			continue
		}
		kind := strings.ToUpper(m[2])
		if kind == "USER" {
			kind = "ROLE"
		}
		verb := strings.ToUpper(m[1])
		if s.Refused {
			verb += " (refused)"
		}
		out[kind+" "+m[3]] = append(out[kind+" "+m[3]], verb+" by "+who)
	}
	return out
}

// createdOnceEach: each database and role is created exactly once, and every change of it comes from the one cluster
// that created it; want names the external resources by "<DATABASE|ROLE> <name>" and the cluster that owns each.
func createdOnceEach(ddl []ddlStatement, clients map[string]string, want map[string]string) []string {
	writes := externalWrites(ddl, clients)
	var out []string
	for name, owner := range want {
		creates := 0
		for _, w := range writes[name] {
			verb, who, _ := strings.Cut(w, " by ")
			if verb == "CREATE" {
				creates++
			}
			if who != owner {
				out = append(out, fmt.Sprintf("%s: %s by %s, which is %s's", name, verb, who, owner))
			}
		}
		if creates != 1 {
			out = append(out, fmt.Sprintf("%s was created %d times", name, creates))
		}
	}
	for name, w := range writes {
		if _, ok := want[name]; !ok {
			out = append(out, fmt.Sprintf("%s, which no cluster declares: %s", name, strings.Join(w, ", ")))
		}
	}
	slices.Sort(out)
	return out
}

// changedOnce: the name was changed by exactly one update message since the first change the index names, which
// left it with the value.
func changedOnce(changes []dnsChange, from int, name, value string) []string {
	messages := map[string]bool{}
	last := ""
	for _, c := range changes[min(from, len(changes)):] {
		if c.Name != name {
			continue
		}
		messages[c.Message] = true
		if c.Op == "add" {
			last = c.Value
		}
	}
	if len(messages) != 1 || !strings.HasSuffix(last, value) {
		return []string{fmt.Sprintf("%s was changed by %d messages, last to %q, not once to %s", name, len(messages), last, value)}
	}
	return nil
}

// droppedOnceBy: each of the external resources was dropped exactly once, by the cluster that owns it, and none of
// the kept ones was dropped; names are "<DATABASE|ROLE> <name>".
func droppedOnceBy(ddl []ddlStatement, clients map[string]string, dropped map[string]string, kept ...string) []string {
	writes := externalWrites(ddl, clients)
	var out []string
	for name, owner := range dropped {
		if n := slices.Index(writes[name], "DROP by "+owner); n < 0 || slices.Contains(writes[name][n+1:], "DROP by "+owner) {
			out = append(out, fmt.Sprintf("%s was not dropped once by %s: %s", name, owner, strings.Join(writes[name], ", ")))
		}
	}
	for _, name := range kept {
		for _, w := range writes[name] {
			if strings.HasPrefix(w, "DROP ") {
				out = append(out, fmt.Sprintf("%s, which stays, was dropped (%s)", name, w))
			}
		}
	}
	slices.Sort(out)
	return out
}

// dnsStable: every name of the zone was changed by at most max update messages since the first change the index
// names, and no message deleted a name without adding it again. The TXT records of external-dns's registry change
// with the names they own and are left out.
func dnsStable(changes []dnsChange, from, maxChanges int) []string {
	messages := map[string]map[string][]dnsChange{} // name -> message -> its changes
	var order []string
	for _, c := range changes[min(from, len(changes)):] {
		if c.Type == "TXT" {
			continue
		}
		if messages[c.Name] == nil {
			messages[c.Name] = map[string][]dnsChange{}
			order = append(order, c.Name)
		}
		messages[c.Name][c.Message] = append(messages[c.Name][c.Message], c)
	}
	var out []string
	for _, name := range order {
		if n := len(messages[name]); n > maxChanges {
			out = append(out, fmt.Sprintf("%s changed %d times", name, n))
		}
		for msg, cs := range messages[name] {
			added := slices.ContainsFunc(cs, func(c dnsChange) bool { return c.Op == "add" })
			if !added {
				out = append(out, fmt.Sprintf("%s was deleted by %s (%s)", name, cs[0].Client, msg))
			}
		}
	}
	return out
}
