package archiveserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/broker"
)

// Downloader reads a range of a point's file or tar for a person: the broker, which alone holds the key that opens
// it, through broker.Client.Download.
type Downloader interface {
	Download(ctx context.Context, in broker.DownloadRequest) (*http.Response, error)
}

// PointDownloadREST serves the subresource recoverypoints/download: GET only, a range of a point's file or of the tar
// of all its files. The API server's delegated authorization has allowed the person get recoverypoints/download of the
// point before the request arrives here; the archive API holds no key and decrypts nothing: it hands the broker the
// person as the API server named them, and the broker asks the cluster again before it decrypts, records the download
// and streams the plaintext, which this server passes on unchanged.
type PointDownloadREST struct {
	Downloads Downloader
}

// New is an empty archive.RecoveryPoint, the subresource's parent kind.
func (r *PointDownloadREST) New() runtime.Object { return &archive.RecoveryPoint{} }

// Destroy releases nothing.
func (r *PointDownloadREST) Destroy() {}

// NamespaceScoped says a point's download belongs to its namespace.
func (r *PointDownloadREST) NamespaceScoped() bool { return true }

// ConnectMethods are the subresource's methods: GET.
func (r *PointDownloadREST) ConnectMethods() []string { return []string{http.MethodGet} }

// NewConnectOptions are a download's query.
func (r *PointDownloadREST) NewConnectOptions() (runtime.Object, bool, string) {
	return &archive.PointDownloadOptions{}, false, ""
}

// Connect streams the range of the point the options name, as the broker answers it for the request's person.
func (r *PointDownloadREST) Connect(ctx context.Context, name string, options runtime.Object, responder rest.Responder) (http.Handler, error) {
	resource := archive.RecoveryPoints.GroupResource()
	opts, ok := options.(*archive.PointDownloadOptions)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("no download options: %T", options))
	}
	namespace, _ := genericapirequest.NamespaceFrom(ctx)
	who, ok := genericapirequest.UserFrom(ctx)
	if !ok || who.GetName() == "" {
		return nil, apierrors.NewUnauthorized("a download names its person")
	}
	dataSet, run, err := archive.ParsePointName(name)
	if err != nil {
		return nil, apierrors.NewNotFound(resource, name)
	}
	if r.Downloads == nil {
		return nil, apierrors.NewServiceUnavailable("this archive API is told no broker, so it serves no download")
	}
	in := broker.DownloadRequest{
		User:      broker.DownloadUser{Name: who.GetName(), UID: who.GetUID(), Groups: who.GetGroups(), Extra: who.GetExtra()},
		Namespace: namespace, DataSet: dataSet, Run: run, Path: opts.Path, Offset: opts.Offset, Length: opts.Length,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		resp, err := r.Downloads.Download(req.Context(), in)
		if err != nil {
			responder.Error(downloadStatus(err, name))
			return
		}
		defer resp.Body.Close()
		for _, h := range []string{"Content-Type", "Content-Length", broker.SizeHeader, broker.DigestHeader} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, resp.Body); err != nil {
			// the answer's length tells the reader that it ended early
			panic(http.ErrAbortHandler)
		}
	}), nil
}

// downloadStatus is the broker's refusal in the API's words.
func downloadStatus(err error, name string) error {
	var refused *broker.DownloadError
	if !errors.As(err, &refused) {
		return apierrors.NewServiceUnavailable("the broker could not be asked: " + err.Error())
	}
	gr := archive.RecoveryPoints.GroupResource()
	switch refused.Status {
	case http.StatusForbidden, http.StatusUnauthorized:
		return apierrors.NewForbidden(gr, name, errors.New(refused.Message))
	case http.StatusNotFound:
		return apierrors.NewNotFound(gr, name)
	case http.StatusBadRequest:
		return apierrors.NewBadRequest(refused.Message)
	case http.StatusConflict:
		return apierrors.NewConflict(gr, name, errors.New(refused.Message))
	default:
		return apierrors.NewServiceUnavailable(refused.Message)
	}
}
