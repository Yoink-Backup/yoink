package coordinator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// observed is the class of what Kubernetes saw end or hold up a step's newest attempt; empty when nothing it saw
// explains the failure. It comes before what the step's program reported: a killed program reports nothing.
func observed(attempts []api.Attempt) failure.Class {
	if len(attempts) == 0 {
		return ""
	}
	switch attempts[len(attempts)-1].Reason {
	case "OOMKilled":
		return failure.OutOfMemory
	case "DeadlineExceeded":
		return failure.Timeout
	case "Evicted":
		return failure.Evicted
	case "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "ErrImageNeverPull":
		return failure.ImageUnavailable
	}
	return ""
}

// stepClass is a failed step's class: what Kubernetes saw of its attempts, else what its Job's own failure says (a
// deadline that the Job controller enforced by deleting the Pod, perhaps before the coordinator saw it), else the class
// its program reported if the catalog knows it, else fallback.
func stepClass(job *batch.Job, attempts []api.Attempt, reported string, fallback failure.Class) failure.Class {
	if c := observed(attempts); c != "" {
		return c
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batch.JobFailed && c.Status == core.ConditionTrue && c.Reason == "DeadlineExceeded" {
			return failure.Timeout
		}
	}
	if failure.Known(reported) {
		return failure.Class(reported)
	}
	return fallback
}

// targetClass is the class of a target service's failure: for a service that stopped or never got ready, what
// Kubernetes saw of that service's own Pod, if it explains it.
func targetClass(err error, attempts []api.Attempt, pod string) failure.Class {
	class := classOf(err, failure.PlatformError)
	if class != failure.ToolFailed && class != failure.Timeout {
		return class
	}
	own := slices.DeleteFunc(slices.Clone(attempts), func(a api.Attempt) bool { return a.Pod != pod })
	if seen := observed(own); seen != "" {
		return seen
	}
	return class
}

// classOf is the class of a failure the coordinator met: the class it was given, a ResourceQuota's refusal, else
// fallback.
func classOf(err error, fallback failure.Class) failure.Class {
	if c := failure.ClassOf(err); c != "" {
		return c
	}
	if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota") {
		return failure.QuotaExceeded
	}
	return fallback
}

// declaration classes err as a declaration that is missing or does not fit, unless it is classed already (a granted
// input that does not exist yet is InputMissing) or the read itself failed: the API server refused or failed it for
// another reason than a missing object, or the request never got an answer (the network, a canceled or expired
// context). That is the platform's own failure, or a transient one.
func declaration(err error) error {
	var status apierrors.APIStatus
	switch {
	case err == nil:
		return nil
	case failure.ClassOf(err) != "":
		return err
	case errors.As(err, &status):
		if !apierrors.IsNotFound(err) {
			return err
		}
	case unanswered(err):
		return err
	}
	return failure.Classed(failure.InvalidDeclaration, err)
}

// unanswered reports a request that never got an answer: its connection could not be made, broke or timed out (refused,
// reset, a name that did not resolve, a TLS handshake or response timeout, a lost HTTP/2 connection, the stream
// ending early), or its context was canceled or expired. It says nothing of what was asked for. A request that could
// never succeed stays a failure: an address that does not parse, a scheme the client does not speak, or a server
// certificate that does not verify.
func unanswered(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var request *url.Error
	if errors.As(err, &request) {
		return !refused(request)
	}
	var connection *net.OpError
	var name *net.DNSError
	var network net.Error
	return errors.As(err, &connection) || errors.As(err, &name) || (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// refused reports a request the client could never have made succeed, whatever the network did.
func refused(request *url.Error) bool {
	var verification *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var address *net.AddrError
	return request.Op == "parse" || errors.As(request.Err, &verification) || errors.As(request.Err, &authority) ||
		errors.As(request.Err, &hostname) || errors.As(request.Err, &invalid) || errors.As(request.Err, &address) ||
		// net/http names an unsupported scheme in an unexported error type, by these words
		strings.HasPrefix(request.Err.Error(), "unsupported protocol scheme")
}
