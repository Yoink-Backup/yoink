package worker

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The tofu-state procedure (Yoink!): its capture writes the archive a tofu-state backup holds (writeStates) as
// the point's file, and the point's restore drill loads the states into the schema of OpenTofu's pg backend in a private
// PostgreSQL target and checks them there. Both scripts are made at capture from the archive, which they check against
// its index first, so a restore runs nothing but psql.

// pgSchema is the schema and table OpenTofu's pg backend keeps its states in.
const pgSchema = "terraform_remote_state"

// listStates lists the source's states with their latest serials, leaves out the excluded ones and refuses a project
// without a state: what a tofu-state backup and the procedure's capture read.
func listStates(ctx context.Context, g gitlab, source api.Source) ([]StateEntry, error) {
	exclude, err := source.ExcludeExpression()
	if err != nil {
		return nil, fmt.Errorf("the source's exclude: %w", err)
	}
	entries, err := g.states(ctx, source.Project)
	if err != nil {
		return nil, err
	}
	if exclude != nil {
		// the states another data set keeps are neither read nor indexed
		entries = slices.DeleteFunc(entries, func(e StateEntry) bool { return exclude.MatchString(e.Name) })
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("project %s has no state", source.Project)
	}
	return entries, nil
}

// CaptureStates writes the archive of the source's states to w, read with token through client, and returns how many
// states it holds.
func CaptureStates(ctx context.Context, w io.Writer, source api.Source, token string, client *http.Client, now time.Time) (int, error) {
	if token == "" {
		return 0, errors.New("no GitLab token (GITLAB_TOKEN)")
	}
	g := gitlab{base: source.URL, token: token, http: client}
	entries, err := listStates(ctx, g, source)
	if err != nil {
		return 0, err
	}
	return len(entries), writeStates(ctx, w, g, source.Project, entries, now.UTC())
}

// archiveState is one state of an archive as a script reads it.
type archiveState struct {
	name string
	data []byte
}

// readStates reads an archive from r, checks every state against its index, and gives each indexed state to each in
// the index's order. The index is the archive's last file, so the states are checked once it is read.
func readStates(r io.Reader, each func(archiveState, StateEntry) error) (int, error) {
	files := map[string][]byte{}
	var index *StateIndex
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("the archive: %w", err)
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxState+1))
		if err != nil {
			return 0, fmt.Errorf("the archive's %s: %w", h.Name, err)
		}
		if len(data) > maxState {
			return 0, fmt.Errorf("the archive's %s is larger than %d bytes", h.Name, maxState)
		}
		if h.Name == stateIndex {
			index = &StateIndex{}
			if err := json.Unmarshal(data, index); err != nil {
				return 0, fmt.Errorf("the archive's index: %w", err)
			}
			continue
		}
		files[h.Name] = data
	}
	if index == nil {
		return 0, errors.New("the archive holds no index")
	}
	stats := map[string]stateFile{}
	for name, data := range files {
		sum := sha256.Sum256(data)
		stats[name] = stateFile{size: int64(len(data)), sum: hex.EncodeToString(sum[:]), json: json.Valid(data)}
	}
	if _, err := checkStates(*index, stats, fmt.Sprint(len(index.States))); err != nil {
		return 0, err
	}
	for _, e := range index.States {
		if err := each(archiveState{name: e.Name, data: files[stateDir+StateFile(e.Name)]}, e); err != nil {
			return 0, err
		}
	}
	return len(index.States), nil
}

// literal is s as a PostgreSQL string literal; a state's name holds no NUL (GitLab's names are paths).
func literal(s string) (string, error) {
	if strings.ContainsRune(s, 0) {
		return "", errors.New("a state's name holds a NUL")
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'", nil
}

// StatesLoadSQL writes the psql script that loads every state of the archive in r into an empty database, in the
// table OpenTofu's pg backend reads (one row per state, its name and its state), and returns how many it loads.
func StatesLoadSQL(r io.Reader, w io.Writer) (int, error) {
	var b strings.Builder
	b.WriteString("BEGIN;\nCREATE SCHEMA " + pgSchema + ";\n")
	b.WriteString("CREATE TABLE " + pgSchema + ".states (id bigserial PRIMARY KEY, name text UNIQUE NOT NULL, data text NOT NULL);\n")
	n, err := readStates(r, func(s archiveState, _ StateEntry) error {
		name, err := literal(s.name)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "INSERT INTO %s.states (name, data) VALUES (%s, convert_from(decode('%s', 'base64'), 'UTF8'));\n",
			pgSchema, name, base64.StdEncoding.EncodeToString(s.data))
		return nil
	})
	if err != nil {
		return 0, err
	}
	b.WriteString("COMMIT;\n")
	_, err = io.WriteString(w, b.String())
	return n, err
}

// StatesVerifySQL writes the psql script that fails unless the restored table holds exactly the archive's states, each
// with the SHA-256 the archive's index gives it, and returns how many it checks.
func StatesVerifySQL(r io.Reader, w io.Writer) (int, error) {
	var rows []string
	n, err := readStates(r, func(s archiveState, e StateEntry) error {
		name, err := literal(s.name)
		if err != nil {
			return err
		}
		rows = append(rows, fmt.Sprintf("(%s, '%s')", name, e.SHA256))
		return nil
	})
	if err != nil {
		return 0, err
	}
	script := fmt.Sprintf(`DO $verify$
DECLARE
  restored bigint;
  differ bigint;
BEGIN
  SELECT count(*) INTO restored FROM %[1]s.states;
  IF restored <> %[2]d THEN
    RAISE EXCEPTION 'the target holds %% states, the point %[2]d', restored;
  END IF;
  SELECT count(*) INTO differ FROM (VALUES
    %[3]s
  ) AS point(name, sha256)
  WHERE NOT EXISTS (SELECT 1 FROM %[1]s.states s
    WHERE s.name = point.name AND encode(sha256(convert_to(s.data, 'UTF8')), 'hex') = point.sha256);
  IF differ > 0 THEN
    RAISE EXCEPTION '%% restored states differ from the point', differ;
  END IF;
END
$verify$;
`, pgSchema, n, strings.Join(rows, ",\n    "))
	_, err = io.WriteString(w, script)
	return n, err
}
