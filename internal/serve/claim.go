package serve

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/flagset"

	auth "k8s.io/api/authentication/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

var claimDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

func runProcedureClaim(ctx context.Context, args []string) error {
	fs := flagset.New("procedure-claim", flag.ContinueOnError)
	ns := fs.String("journal", "", "namespace of the preauthorized step Lease")
	name := fs.String("ticket", "", "name of the one-use Lease")
	pin := fs.String("digest", "", "SHA-256 of the authorized frozen step")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 || len(validation.IsDNS1123Label(*ns)) != 0 || len(validation.IsDNS1123Subdomain(*name)) != 0 || !claimDigest.MatchString(*pin) {
		return errors.New("procedure-claim requires --journal, --ticket and --digest")
	}
	client, _, err := inCluster()
	if err != nil {
		return err
	}
	return claimStep(ctx, client, *ns, *name, *pin, time.Now)
}

func claimStep(ctx context.Context, client kubernetes.Interface, ns, name, pin string, now func() time.Time) error {
	review, err := client.AuthenticationV1().SelfSubjectReviews().Create(ctx, &auth.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("review claimant identity: %w", err)
	}
	who := review.Status.UserInfo
	raw, sa := strings.CutPrefix(who.Username, "system:serviceaccount:")
	execution, account, ok := strings.Cut(raw, ":")
	names := who.Extra["authentication.kubernetes.io/pod-name"]
	uids := who.Extra["authentication.kubernetes.io/pod-uid"]
	if !sa || !ok || execution == "" || account == "" || len(names) != 1 || names[0] == "" || len(uids) != 1 || uids[0] == "" {
		return errors.New("claim needs a Pod-bound service account")
	}
	leases := client.CoordinationV1().Leases(ns)
	ticket, err := leases.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read step ticket: %w", err)
	}
	grant := ticket.Annotations
	if ticket.DeletionTimestamp != nil || ticket.ResourceVersion == "" || ticket.Spec.HolderIdentity != nil || ticket.Spec.AcquireTime != nil {
		return errors.New("step ticket unavailable or already claimed")
	}
	if grant[api.Key("account")] != who.Username || grant[api.Key("step-digest")] != pin || !claimDigest.MatchString(pin) {
		return errors.New("ticket does not authorize this account and step")
	}
	pod, err := client.CoreV1().Pods(execution).Get(ctx, names[0], metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read bound Pod: %w", err)
	}
	owner := metav1.GetControllerOf(pod)
	if string(pod.UID) != uids[0] || pod.DeletionTimestamp != nil || pod.Spec.ServiceAccountName != account ||
		owner == nil || owner.APIVersion != "batch/v1" || owner.Kind != "Job" || owner.UID == "" || string(owner.UID) != grant[api.Key("job-uid")] {
		return errors.New("bound Pod does not belong to the authorized Job")
	}
	if pod.Spec.RestartPolicy != core.RestartPolicyNever || pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		return errors.New("step Pod requires restartPolicy Never and explicit token mounts")
	}
	if dispatch.ExposesClaimCredentials(pod.Spec, grant[api.Key("token-audience")]) {
		return errors.New("step Pod exposes a service account projection outside its trusted init containers")
	}
	at := now().UTC()
	deadline, err := time.Parse(time.RFC3339Nano, grant[api.Key("expires-at")])
	if err != nil {
		return errors.New("step ticket has no valid deadline")
	}
	// a Pod that waited for a node past its approval's expiry has the approval's lifetime from its start
	if started := pod.Status.StartTime; started != nil && started.Add(dispatch.ApprovalLifetime).After(deadline) {
		deadline = started.Add(dispatch.ApprovalLifetime)
	}
	if !at.Before(deadline) {
		return fmt.Errorf("step ticket expired at %s", deadline.UTC().Format(time.RFC3339))
	}
	ticket.Spec.HolderIdentity = &uids[0]
	ticket.Spec.AcquireTime = &metav1.MicroTime{Time: at}
	// The API server checks the resourceVersion read above. Never retry an
	// uncertain update or clear a successful claim, even for the same Pod.
	_, err = leases.Update(ctx, ticket, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("consume step ticket: %w", err)
	}
	return nil
}
