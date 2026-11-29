package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// The drill's paths: the namespace's key of an archive bucket's data set, and the grant of its record.
const (
	DrillIdentityPath = "/v1/drill/identity"
	DrillRecordPath   = "/v1/drill/record"
)

// DrillRequest names the data set a drill tests and, for its record, the run and the record's checksums.
type DrillRequest struct {
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
	Run       string `json:"run,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	MD5       string `json:"md5,omitempty"`
}

// DrillIdentity is the namespace's key, which decrypts the data set's copies.
type DrillIdentity struct {
	Identity string `json:"identity"`
}

// drill authenticates the drill's ServiceAccount (Config.Drill) and admits only the data sets it may test
// (Config.DrillDataSets): the archive buckets' copies, which no worker of their namespace tests.
func (s *Server) drill(r *http.Request) (repository.DataSet, DrillRequest, error) {
	var in DrillRequest
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return repository.DataSet{}, in, refuse(http.StatusUnauthorized, "token", "no bearer token")
	}
	namespace, account, err := s.Reviewer.Review(r.Context(), token)
	if err != nil {
		return repository.DataSet{}, in, refuse(http.StatusUnauthorized, "token", "the token is not valid for the broker")
	}
	if s.Config.Drill == "" || namespace+"/"+account != s.Config.Drill {
		return repository.DataSet{}, in, refuse(http.StatusForbidden, "drill-account", "%s/%s is not the drill", namespace, account)
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&in); err != nil {
		return repository.DataSet{}, in, refuse(http.StatusBadRequest, "request", "the request is no drill request")
	}
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	if err := d.Validate(); err != nil {
		return d, in, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	if !slices.Contains(s.Config.DrillDataSets, d.String()) {
		return d, in, refuse(http.StatusForbidden, "drill-data-set", "%s is no data set the drill tests", d)
	}
	return d, in, nil
}

func (s *Server) answerDrill(w http.ResponseWriter, answer any, err error) {
	var ref *refusal
	switch {
	case errors.As(err, &ref):
		s.count(s.refused, ref.reason)
		http.Error(w, ref.err.Error(), ref.status)
	case err != nil:
		s.Log.Error("drill", "error", err.Error())
		http.Error(w, "the broker failed", http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// drillIdentity hands the drill the namespace's key of a data set it tests.
func (s *Server) drillIdentity(w http.ResponseWriter, r *http.Request) {
	d, _, err := s.drill(r)
	if err != nil {
		s.answerDrill(w, nil, err)
		return
	}
	master, err := s.master()
	if err != nil {
		s.answerDrill(w, nil, err)
		return
	}
	id, err := repository.NamespaceIdentity(master, s.Config.Cluster, d.Namespace)
	if err != nil {
		s.answerDrill(w, nil, err)
		return
	}
	s.Log.Info("drill identity", "dataSet", d.String())
	s.answerDrill(w, DrillIdentity{Identity: id.String()}, nil)
}

// drillRecord grants the drill the upload of its record of a current run.
func (s *Server) drillRecord(w http.ResponseWriter, r *http.Request) {
	d, in, err := s.drill(r)
	if err == nil {
		err = s.fresh(in.Run)
	}
	if err == nil {
		err = validSums(store.Sums{SHA256: in.SHA256, MD5: in.MD5})
	}
	var key string
	if err == nil {
		if key, err = d.RecordKey("drill", in.Run); err != nil {
			err = refuse(http.StatusBadRequest, "record", "%v", err)
		}
	}
	if err != nil {
		s.answerDrill(w, nil, err)
		return
	}
	g, err := s.grant(s.Config.RecordBucket, key, store.Sums{SHA256: in.SHA256, MD5: in.MD5})
	s.Log.Info("drill record", "dataSet", d.String(), "run", in.Run)
	s.answerDrill(w, g, err)
}

// DrillClient asks the broker for a drill's key and its record's grant with the drill's projected token (audience
// backup-broker), read at every request.
type DrillClient struct {
	URL       string
	TokenFile string
	HTTP      *http.Client
}

func (c *DrillClient) call(ctx context.Context, path string, in DrillRequest, out any) error {
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return fmt.Errorf("the drill's token: %w", err)
	}
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("the broker: %w", err)
	}
	defer resp.Body.Close()
	data, err := store.ReadLimited(resp.Body, 1<<20)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the broker refused %s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.Unmarshal(data, out)
}

// Identity asks for the namespace's key of a data set the drill tests.
func (c *DrillClient) Identity(ctx context.Context, namespace, dataSet string) (*age.X25519Identity, error) {
	var answer DrillIdentity
	if err := c.call(ctx, DrillIdentityPath, DrillRequest{Namespace: namespace, DataSet: dataSet}, &answer); err != nil {
		return nil, err
	}
	return age.ParseX25519Identity(answer.Identity)
}

// Record asks for the grant of the record of a drill's run, whose body has the given checksums.
func (c *DrillClient) Record(ctx context.Context, namespace, dataSet, run string, sums store.Sums) (store.Grant, error) {
	var g store.Grant
	err := c.call(ctx, DrillRecordPath, DrillRequest{Namespace: namespace, DataSet: dataSet, Run: run, SHA256: sums.SHA256, MD5: sums.MD5}, &g)
	return g, err
}

// WriteRecord stores a drill's record of a run in the records' repository: the broker's grant, then the upload with
// upload, which reaches the object storage.
func (c *DrillClient) WriteRecord(ctx context.Context, upload *http.Client, namespace, dataSet, run string, body []byte) error {
	g, err := c.Record(ctx, namespace, dataSet, run, store.SumsOf(body))
	if err != nil {
		return err
	}
	resp, err := store.Send(ctx, upload, g, body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the record's upload answers %d", resp.StatusCode)
	}
	return nil
}
