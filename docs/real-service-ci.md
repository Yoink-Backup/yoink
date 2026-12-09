# Real-service CI

## Overview

The drivers' tests run against emulators or a stand-in, which enforce no retention lock (see
[store backends](reference/store-backends.md)). The workflow `real-services` (`.github/workflows/real-services.yml`)
runs the `azureBlob` and `gcs` drivers' proofs against Azure Blob Storage and Google Cloud Storage themselves, so that
a driver's status can move from emulator or stand-in to **Verified**. This page tells maintainers what a run does and
how to set up the two clouds for it.

## What a run does

1. It creates its own containers or buckets (`yoink-ci-<start>-<random>`), locked for one day, the shortest either
   service allows.
2. It runs the conformance suite (`internal/store/storetest`): a compliance lock on every write, a create that fails
   when the object exists (in a grant too), the checksum verified on upload (a corrupted part is refused), reads by
   version.
3. It proves that an identity with the rights to delete versions and to set locks can still neither delete a locked
   version nor shorten its lock.
4. It streams a copy of a 21 MB object between two locked stores as the copier does.
5. It removes what it can. Locked objects outlast the run; a later run removes the containers and buckets of runs
   more than two days old.

The workflow runs weekly, by hand (**Run workflow**), and on a pull request that changes `internal/azblob`,
`internal/gcs` or `internal/store` once a maintainer adds the label `real-services`. It is no required check. A job
whose cloud lacks any of its repository variables passes with a notice and runs nothing.

The jobs hold no stored key: each signs in with its GitHub OIDC token, which Azure workload identity federation
and Google Cloud Workload Identity Federation exchange for short-lived tokens. Both trust only the subject
`repo:Yoink-Backup/yoink:environment:real-services`, which names the jobs' environment.

!!! warning
    A labelled pull request runs its own code with the clouds' access. Read the change before you add the label. Pull
    requests from forks get no OIDC token and cannot sign in.

## Azure

Do this once, with the Azure CLI, in a subscription of the project's own:

1. Create a resource group and a storage account with blob versioning on and shared keys off (the run uses tokens
   only):

    ```shell
    az group create --name <resource-group> --location <location>
    az storage account create --name <storage-account> --resource-group <resource-group> --location <location> \
      --sku Standard_LRS --kind StorageV2 --min-tls-version TLS1_2 \
      --allow-blob-public-access false --allow-shared-key-access false
    az storage account blob-service-properties update --account-name <storage-account> \
      --resource-group <resource-group> --enable-versioning true
    ```

2. Create the application the workflow signs in as, and trust the workflow's environment:

    ```shell
    az ad app create --display-name yoink-real-services          # prints the appId: <client-id>
    az ad sp create --id <client-id>
    az ad app federated-credential create --id <client-id> --parameters '{
      "name": "yoink-real-services",
      "issuer": "https://token.actions.githubusercontent.com",
      "subject": "repo:Yoink-Backup/yoink:environment:real-services",
      "audiences": ["api://AzureADTokenExchange"]}'
    ```

3. Grant the application a custom role on the storage account alone: the run creates its containers and their locked
   policies, writes, reads, and tries to delete versions and set policies, which the lock must refuse:

    ```json
    {
      "Name": "Yoink real-service CI",
      "Description": "Creates the real-service runs' containers and proves their locks",
      "Actions": [
        "Microsoft.Storage/storageAccounts/blobServices/containers/read",
        "Microsoft.Storage/storageAccounts/blobServices/containers/write",
        "Microsoft.Storage/storageAccounts/blobServices/containers/delete",
        "Microsoft.Storage/storageAccounts/blobServices/containers/immutabilityPolicies/write",
        "Microsoft.Storage/storageAccounts/blobServices/containers/immutabilityPolicies/lock/action",
        "Microsoft.Storage/storageAccounts/blobServices/generateUserDelegationKey/action"
      ],
      "DataActions": [
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/read",
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/write",
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action",
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/delete",
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/deleteBlobVersion/action",
        "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/immutableStorage/runAsSuperUser/action"
      ],
      "AssignableScopes": ["<storage-account-id>"]
    }
    ```

    ```shell
    az role definition create --role-definition @role.json
    az role assignment create --assignee <client-id> --role "Yoink real-service CI" --scope <storage-account-id>
    ```

    `<storage-account-id>` is `az storage account show --name <storage-account> --query id --output tsv`.

## Google Cloud

Do this once, with the gcloud CLI, in a project used for nothing else: the run's role is granted on the project, since
the run creates its buckets.

1. Enable the APIs and create the service account the workflow acts as:

    ```shell
    gcloud services enable iam.googleapis.com iamcredentials.googleapis.com sts.googleapis.com storage.googleapis.com \
      --project <project-id>
    gcloud iam service-accounts create yoink-real-services --project <project-id>
    ```

2. Create a workload identity pool and a provider that admits only this repository's environment
   (`1476580898` is the repository's ID, which a re-created repository of the same name does not have):

    ```shell
    gcloud iam workload-identity-pools create github --location global --project <project-id>
    gcloud iam workload-identity-pools providers create-oidc yoink --location global --project <project-id> \
      --workload-identity-pool github --issuer-uri https://token.actions.githubusercontent.com \
      --attribute-mapping google.subject=assertion.sub \
      --attribute-condition "assertion.repository_id == '1476580898' && assertion.environment == 'real-services'"
    gcloud iam service-accounts add-iam-policy-binding \
      yoink-real-services@<project-id>.iam.gserviceaccount.com --role roles/iam.workloadIdentityUser \
      --member "principal://iam.googleapis.com/projects/<project-number>/locations/global/workloadIdentityPools/github/subject/repo:Yoink-Backup/yoink:environment:real-services"
    ```

3. Grant the service account a custom role: the run creates its buckets and an HMAC key of the service account for
   the driver, which the run removes when it ends, and tries to delete generations and shorten retentions, which the
   lock must refuse:

    ```shell
    gcloud iam roles create yoinkRealServices --project <project-id> --title "Yoink real-service CI" \
      --permissions storage.buckets.create,storage.buckets.delete,storage.buckets.list,storage.objects.create,storage.objects.delete,storage.objects.get,storage.objects.list,storage.objects.update,storage.objects.setRetention,storage.hmacKeys.create,storage.hmacKeys.list,storage.hmacKeys.update,storage.hmacKeys.delete
    gcloud projects add-iam-policy-binding <project-id> --role projects/<project-id>/roles/yoinkRealServices \
      --member serviceAccount:yoink-real-services@<project-id>.iam.gserviceaccount.com
    ```

!!! note
    The `gcs` driver signs with HMAC keys. An organisation policy `storage.restrictAuthTypes` that refuses HMAC keys
    must exempt the project.

## Repository variables

Set these as variables (not secrets: none of them is one) of the repository or of its environment `real-services`:

| Variable | Value |
| --- | --- |
| `YOINK_AZURE_TENANT_ID` | The Entra ID tenant's ID |
| `YOINK_AZURE_CLIENT_ID` | The application's `<client-id>` |
| `YOINK_AZURE_SUBSCRIPTION_ID` | The subscription of the storage account |
| `YOINK_AZURE_RESOURCE_GROUP` | `<resource-group>` |
| `YOINK_AZURE_STORAGE_ACCOUNT` | `<storage-account>` |
| `YOINK_GCP_PROJECT_ID` | `<project-id>` |
| `YOINK_GCP_WORKLOAD_IDENTITY_PROVIDER` | `projects/<project-number>/locations/global/workloadIdentityPools/github/providers/yoink` |
| `YOINK_GCP_SERVICE_ACCOUNT` | `yoink-real-services@<project-id>.iam.gserviceaccount.com` |
| `YOINK_GCS_LOCATION` | The location of the run's buckets, a region of your choice |

Then start the workflow by hand once.

## Cost

With weekly runs, both clouds together cost well below USD 0.10 a month:

| What a run uses | How much |
| --- | --- |
| Storage | About 60 MB per cloud, which stays until a later run removes it: a few hundred megabyte-days |
| Requests | Some hundred, a few cents |
| Egress | The runner's reads, under 0.3 GB |
| Containers, buckets, policies, HMAC keys, federation | Neither service charges for them |

## Further reading

- [Store backends](reference/store-backends.md): the capabilities each driver proves and its status.
- [Hosting contract](hosting-contract.md#object-storage): what a hosting's object storage must have enabled.
