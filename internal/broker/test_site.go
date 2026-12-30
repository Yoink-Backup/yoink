package broker

import (
	"fmt"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// TestSite is a site besides the capture site whose copies scheduled restore tests may read: the buckets of its points
// and of the objects they reference. The broker reads them with a key of its own (Config.TestKeyDir), which can only
// read, and grants a read there only to an unfinished Restore whose schedule names the site (FetchablePoints). The
// writer's key reads no other site than the capture site, and no request is answered from another site than the one it
// names.
type TestSite struct {
	BackupBucket string
	ObjectBucket string
}

// captureSite reports whether a request's site is the capture site, which one that names none reads.
func (s *Server) captureSite(site string) bool { return site == "" || site == s.Config.Site }

// backupsAt opens the repository of a site's points for reading.
func (s *Server) backupsAt(site string) (store.Store, error) {
	if s.captureSite(site) {
		return s.writer(s.Config.BackupBucket)
	}
	return s.testSite(site, func(t TestSite) string { return t.BackupBucket })
}

// objectsAt opens the repository of the objects a site's points reference for reading.
func (s *Server) objectsAt(site string) (store.Store, error) {
	if s.captureSite(site) {
		return s.writer(s.Config.ObjectBucket)
	}
	return s.testSite(site, func(t TestSite) string { return t.ObjectBucket })
}

// testSite opens a bucket of a TestSite with the site's read-only key, read at each request as the writer's is.
func (s *Server) testSite(site string, bucket func(TestSite) string) (store.Store, error) {
	t, ok := s.Config.TestSites[site]
	if !ok || s.OpenTestSite == nil {
		return nil, refuse(http.StatusConflict, "site", "the broker has no read-only key of site %s, so no restore test can read the copies there: the broker's flag --test-site names no such site (chart value broker.testSites)", site)
	}
	key, err := config.Key(s.Config.TestKeyDir, site)
	if err != nil {
		return nil, refuse(http.StatusConflict, "site-key", "the broker has no read-only key of site %s, so no restore test can read the copies there: --test-key-dir (chart value keys.testReader): %v", site, err)
	}
	return s.OpenTestSite(site, bucket(t), key)
}

// versionAt is the version of a stored object a read at a site names. A chunk index names the versions of the capture
// site, and a site gives every object it stores a version of its own: elsewhere a read names none and gets the current
// one, which the worker checks against the length and SHA-256 the index records, as it checks every other.
func (s *Server) versionAt(site, version string) string {
	if s.captureSite(site) {
		return version
	}
	return ""
}

// AnswersFor refuses an answer of the broker that does not name the site its request asked for: a broker of a version
// that knows no sites ignores the request's and answers from the capture site.
func AnswersFor(asked, answered string) error {
	if asked == answered {
		return nil
	}
	return fmt.Errorf("the broker did not answer for the copy at site %s", asked)
}
