package serve

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The coordinator learns the API server's audiences from its own token, a string or a list, and refuses a token that
// names none, so that no grant can give a step a token the API server accepts.
func TestTheCoordinatorReadsTheAPIServersAudiencesFromItsToken(t *testing.T) {
	jwt := func(payload string) string {
		return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".c2ln"
	}
	for payload, want := range map[string][]string{
		`{"aud":["https://kubernetes.default.svc","api"]}`: {"https://kubernetes.default.svc", "api"},
		`{"aud":"https://kubernetes.default.svc"}`:         {"https://kubernetes.default.svc"},
		`{"aud":[]}`: nil,
		`{}`:         nil,
	} {
		file := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(file, []byte(jwt(payload)), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := tokenAudiences(file)
		if want == nil {
			if err == nil {
				t.Fatalf("%s: audiences %v", payload, got)
			}
			continue
		}
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: %v, %v", payload, got, err)
		}
	}
}
