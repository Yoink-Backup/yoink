package e2e_test

import (
	"slices"
	"strings"
	"testing"
)

// A statement PostgreSQL refused created nothing: a provider that sends CREATE DATABASE before the owner's role
// exists and again after it made one database. A refused statement of another cluster is still a write to a resource
// that is not its own.
func TestARefusedCreateMakesNoSecondResourceButStillCountsAsAnotherClustersWrite(t *testing.T) {
	own := `1796068621.547|172.18.0.7(44854)|postgres|postgres|LOG:  statement: CREATE DATABASE "shop" OWNER "shop"
1796068621.547|172.18.0.7(44854)|postgres|postgres|ERROR:  role "shop" does not exist
1796068621.547|172.18.0.7(44854)|postgres|postgres|STATEMENT:  CREATE DATABASE "shop" OWNER "shop"
1796068621.577|172.18.0.7(53325)|postgres|postgres|LOG:  statement: CREATE ROLE "shop" PASSWORD 'x' LOGIN
1796068621.644|172.18.0.7(47921)|postgres|postgres|LOG:  statement: CREATE DATABASE "shop" OWNER "shop"
1796068621.716|172.18.0.7(59058)|postgres|postgres|LOG:  statement: ALTER ROLE "shop" CONNECTION LIMIT -1
`
	other := `1796068621.800|172.18.0.8(41000)|postgres|postgres|LOG:  statement: CREATE DATABASE "shop" OWNER "shop"
1796068621.801|172.18.0.8(41000)|postgres|postgres|ERROR:  database "shop" already exists
`
	changes := schemaChanges(own)
	var refused []string
	for _, s := range changes {
		if s.Refused {
			refused = append(refused, s.Client+" "+s.SQL)
		}
	}
	if want := []string{`172.18.0.7 CREATE DATABASE "shop" OWNER "shop"`}; !slices.Equal(refused, want) {
		t.Fatalf("refused %q, want %q", refused, want)
	}
	clients := map[string]string{"172.18.0.7": "target", "172.18.0.8": "source"}
	want := map[string]string{"DATABASE shop": "target", "ROLE shop": "target"}
	if v := createdOnceEach(changes, clients, want); len(v) > 0 {
		t.Fatalf("a refused CREATE counts as a second database: %v", v)
	}
	v := createdOnceEach(schemaChanges(own+other), clients, want)
	if len(v) != 1 || !strings.Contains(v[0], "DATABASE shop: CREATE (refused) by source, which is target's") {
		t.Fatalf("another cluster's refused CREATE: %v", v)
	}
}
