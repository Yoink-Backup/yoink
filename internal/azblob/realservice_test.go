package azblob_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/store/storetest"
)

// The real-service run's variables (docs/real-service-ci.md): the Entra ID tenant and the application whose federated
// credential trusts the workflow, and the storage account it tests in, with blob versioning on.
const (
	envTenant         = "YOINK_AZURE_TENANT_ID"
	envClient         = "YOINK_AZURE_CLIENT_ID"
	envSubscription   = "YOINK_AZURE_SUBSCRIPTION_ID"
	envResourceGroup  = "YOINK_AZURE_RESOURCE_GROUP"
	envStorageAccount = "YOINK_AZURE_STORAGE_ACCOUNT"

	armAPIVersion = "2023-05-01"
	// a run's containers are removed once their locks of one day have ended
	staleAfter = 48 * time.Hour
)

// azure is a real-service run's access to the storage account: Azure Resource Manager for the containers and their
// policies, the Blob service for what the driver's identities may not do.
type azure struct {
	t                       *testing.T
	tenant, client, account string
	containers              string // the account's containers in Azure Resource Manager
	management, blob        string // bearer tokens
	names                   map[store.Store]string
	assertion               func() string
}

// TestTheRealService runs the driver's proofs against Azure Blob Storage, signed in with the workflow's federated
// identity and no stored key: the conformance suite on a container whose locked policy locks each version for a day,
// the refusals of a delete and of a shortened lock, the copier's streamed copy and a log container's removals. Each run
// creates its containers; the locked ones are removed by a later run once their locks have ended.
func TestTheRealService(t *testing.T) {
	env := storetest.RealService(t, envTenant, envClient, envSubscription, envResourceGroup, envStorageAccount)
	a := &azure{t: t, tenant: env[envTenant], client: env[envClient], account: env[envStorageAccount],
		containers: "https://management.azure.com/subscriptions/" + env[envSubscription] + "/resourceGroups/" +
			env[envResourceGroup] + "/providers/Microsoft.Storage/storageAccounts/" + env[envStorageAccount] +
			"/blobServices/default/containers",
		names:     map[store.Store]string{},
		assertion: func() string { return storetest.GitHubIDToken(t, "api://AzureADTokenExchange") },
	}
	a.management = a.token("https://management.azure.com/.default")
	a.blob = a.token("https://storage.azure.com/.default")
	a.sweep()

	run := storetest.RunName(time.Now())
	points, copies, logs := a.container(run, true), a.container(run+"-copies", true), a.container(run+"-logs", false)
	t.Cleanup(func() {
		a.remove(run + "-logs")
		for _, name := range []string{run, run + "-copies"} {
			if err := a.removeContainer(name); err != nil {
				t.Logf("%s stays until its locks end, for a later run to remove: %v", name, err)
			}
		}
	})

	storetest.Run(t, storetest.Backend{Store: points, HTTP: http.DefaultClient, LockDays: 1, Versions: true})
	t.Run("refusals", func(t *testing.T) {
		storetest.RunRefusals(t, storetest.Refusals{Locked: points, Unlocked: logs, LockDays: 1,
			DeleteVersion: a.deleteVersion, Retain: func(ctx context.Context, key, version string, until time.Time) error {
				return a.retain(ctx, points, key, version, until)
			}})
	})
	t.Run("streamed copy", func(t *testing.T) { storetest.RunStreamedCopy(t, points, copies, 1) })
	t.Run("removals", func(t *testing.T) { storetest.RunRemover(t, logs) })
}

// token is a bearer token of the workflow's identity for scope, for a fresh federated credential.
func (a *azure) token(scope string) string {
	a.t.Helper()
	var answer struct {
		Token string `json:"access_token"`
	}
	_, err := storetest.Form(context.Background(), azblob.DefaultAuthority+"/"+url.PathEscape(a.tenant)+"/oauth2/v2.0/token", url.Values{
		"grant_type": {"client_credentials"}, "client_id": {a.client}, "scope": {scope},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {a.assertion()},
	}, &answer)
	if err != nil || answer.Token == "" {
		a.t.Fatalf("a token for %s: %v", scope, err)
	}
	return answer.Token
}

func (a *azure) arm(method, path string, headers map[string]string, in, out any) error {
	_, err := storetest.Call(context.Background(), method, a.containers+path+"?api-version="+armAPIVersion, a.management, headers, in, out)
	return err
}

// container creates a container of the run and returns the driver's store of it: with version-level immutability and
// a locked default policy of one day when locked, the shortest Azure allows.
func (a *azure) container(name string, locked bool) store.Store {
	a.t.Helper()
	props := map[string]any{}
	if locked {
		props["immutableStorageWithVersioning"] = map[string]any{"enabled": true}
	}
	if err := a.arm(http.MethodPut, "/"+name, nil, map[string]any{"properties": props}, nil); err != nil {
		a.t.Fatal(err)
	}
	if locked {
		var policy struct {
			ETag string `json:"etag"`
		}
		if err := a.arm(http.MethodPut, "/"+name+"/immutabilityPolicies/default", nil, map[string]any{"properties": map[string]any{
			"immutabilityPeriodSinceCreationInDays": 1, "allowProtectedAppendWrites": false,
		}}, &policy); err != nil {
			a.t.Fatal(err)
		}
		if err := a.arm(http.MethodPost, "/"+name+"/immutabilityPolicies/default/lock", map[string]string{"If-Match": policy.ETag}, nil, nil); err != nil {
			a.t.Fatal(err)
		}
	}
	return a.store(name)
}

func (a *azure) store(name string) store.Store {
	a.t.Helper()
	c, err := azblob.New(azblob.Config{Endpoint: "https://" + a.account + ".blob.core.windows.net", Container: name,
		Key: store.Credentials{Tenant: a.tenant, Client: a.client, FederatedToken: a.assertion()}})
	if err != nil {
		a.t.Fatal(err)
	}
	a.names[c] = name
	return c
}

func (a *azure) removeContainer(name string) error {
	return a.arm(http.MethodDelete, "/"+name, nil, nil, nil)
}

// blobCall sends a Blob service request about an object of a container with the identity's own token.
func (a *azure) blobCall(ctx context.Context, method, container, key string, query url.Values, headers map[string]string) error {
	h := map[string]string{"x-ms-version": azblob.APIVersion, "x-ms-date": time.Now().UTC().Format(http.TimeFormat)}
	for k, v := range headers {
		h[k] = v
	}
	u := "https://" + a.account + ".blob.core.windows.net/" + container + "/" + key + "?" + query.Encode()
	_, err := storetest.Call(ctx, method, u, a.blob, h, nil, nil)
	return err
}

func (a *azure) deleteVersion(ctx context.Context, s store.Store, key, version string) error {
	return a.blobCall(ctx, http.MethodDelete, a.names[s], key, url.Values{"versionid": {version}}, nil)
}

// retain sets a version's policy, locked, until (Set Blob Immutability Policy).
func (a *azure) retain(ctx context.Context, s store.Store, key, version string, until time.Time) error {
	return a.blobCall(ctx, http.MethodPut, a.names[s], key, url.Values{"comp": {"immutabilityPolicies"}, "versionid": {version}},
		map[string]string{"x-ms-immutability-policy-until-date": until.UTC().Format(http.TimeFormat), "x-ms-immutability-policy-mode": "Locked"})
}

// remove deletes a container whose locks have ended: at once, or, where Azure refuses that while it holds versions,
// after its blobs and their versions.
func (a *azure) remove(name string) {
	if err := a.removeContainer(name); err == nil {
		return
	}
	ctx, s := context.Background(), a.store(name)
	objects, _ := s.List(ctx, "")
	for _, o := range objects {
		_ = a.blobCall(ctx, http.MethodDelete, name, o.Key, url.Values{}, nil)
	}
	versions, _ := s.ListVersions(ctx, "")
	for _, v := range versions {
		_ = a.deleteVersion(ctx, s, v.Key, v.VersionID)
	}
	if err := a.removeContainer(name); err != nil {
		a.t.Logf("%s stays: %v", name, err)
	}
}

// sweep removes the containers of earlier runs whose locks have ended.
func (a *azure) sweep() {
	var listed struct {
		Value []struct {
			Name string `json:"name"`
		} `json:"value"`
	}
	if err := a.arm(http.MethodGet, "", nil, nil, &listed); err != nil {
		a.t.Fatal(err)
	}
	for _, c := range listed.Value {
		if at, ok := storetest.StartOf(c.Name); ok && time.Since(at) > staleAfter {
			a.remove(c.Name)
		}
	}
}
