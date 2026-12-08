# Git switchover action

## Overview

`git-commit-and-wait` asks a configuration manager for a change where the manager reads its desired state: it commits
the change to the manager's Git repository and waits until the manager reports it applied. Use it for every change
to something a GitOps controller or an infrastructure pipeline owns, such as an alias record that moves traffic, a
flag in a cluster's definition or a replica count: patching the live object instead would be reverted at the next
sync, and the two would fight.

It runs `git_change.py` in the upstream Python image of the Debian variant, which ships git, so no image of this
project is involved. It reaches the repository over HTTPS with a binding `repository` and the cluster with a binding
`api` (see [the conventions](../README.md#conventions)).

## Bindings

| Binding | Format | Files |
| --- | --- | --- |
| `repository` | `git-https` (declared in [`manifests.yaml`](./manifests.yaml)) | `url` (the clone URL), `username`, `password` (a token that may push to the branches the action pushes to), optionally `apiToken` (the token that opens a review request, `password` when absent) |
| `api` | `kubernetes-api` | `server`, `token`, `ca.crt` of the cluster that applies the change |

## Parameters

| Parameter | Default | Meaning |
| --- | --- | --- |
| `branch` | `main` | The branch the configuration manager reads |
| `path` | required | The file the change writes |
| `template` | required | The file's new content; `${name}` takes the value of `name` (Python's `string.Template`) |
| `values` | `[]` | `<name>=<value>` for the template |
| `message` | `""` | The commit message, `Switchover: change <path>` when empty |
| `reviewBranch` | `""` | Push here instead, for a person to merge into `branch` by any merge method |
| `reviewRequest` | `""` | `gitlab` or `github`: open a merge request or pull request of `reviewBranch` into `branch`; none when empty |
| `reviewLabels` | `[]` | The labels of the review request, such as the one a merge gate or a bot acts on |
| `reviewDescription` | `""` | The review request's description (GitLab) or body (GitHub); `${name}` takes the value of `name`, as in `template`; none when empty |
| `reviewProject` | `""` | The repository's path on the forge (`<group>/<project>`, `<owner>/<repository>`); the clone URL's path when empty |
| `forgeApi` | `""` | The forge's API base URL; when empty `https://<host>/api/v4` for GitLab, `https://api.github.com` for github.com and `https://<host>/api/v3` for GitHub Enterprise |
| `waitResource`, `waitNamespace`, `waitName` | `""` | The object that reports what the manager applied, as `<group>/<resource>`; no wait when empty |
| `revisionField` | `status.sync.revision` | The field of that object that holds the applied commit |
| `timeout` | `15m` | How long to wait for the merge and the apply together |

The object that reports the applied revision depends on the manager:

| Manager | `waitResource` | `revisionField` |
| --- | --- | --- |
| Argo CD | `argoproj.io/applications` | `status.sync.revision` (also for several sources, see below) |
| Flux | `kustomize.toolkit.fluxcd.io/kustomizations` | `status.lastAppliedRevision` (`main@sha1:<commit>`) |

## What it does

1. It renders the template and compares it with the file on `branch`. If the file holds it already, it commits nothing.
2. Otherwise it writes `/work/record.json` with the file's content before and after, and then commits and pushes. A
   push that loses a race is rebased onto the moved branch and retried.
3. With `reviewBranch`, it pushes there and waits until `branch` holds the content, which also works after a squash
   or rebase merge. With `reviewRequest` it first opens the merge request (GitLab) or pull request (GitHub) of
   `reviewBranch` into `branch`, titled with the commit message's first line, labelled `reviewLabels` and described
   by `reviewDescription`, through the forge's API with the repository binding's `apiToken` (else its `password`); a
   resumed run finds the open request again, adds the labels it lacks and sets the description when it differs,
   instead of opening a second one. Give the request the context a reviewer or a review bot needs, such as what the
   steps before it did: a request without one may be judged riskier than it is. The token needs the right to open requests and
   set labels (GitLab: the `api` scope; GitHub: pull requests and issues, write). The summary's `request` is its URL.
4. It waits until the object reports, in `revisionField`, the commit of `branch` that holds the change or a later
   commit: a manager that applied a newer commit has applied this change too. A field that holds a list counts when
   any of its commits does. An Argo CD Application with several sources (`spec.sources`) has no
   `status.sync.revision` and reports one commit per source in `status.sync.revisions`, which the default field then
   reads; a source of another repository holds no commit of this one and does not count.

While it waits, the action prints to standard error, which the switchover shows in the terminal, what it waits for:
the request to merge, or what the object reports, at once and then every minute.

`check` exits 0 when `branch` holds the content and the manager reports it applied, so a resumed run does not commit
twice. `undo` commits the content before the same way (deleting a file the run created) and waits alike. It refuses
when someone changed the file after the run, because putting the old content back would overwrite their change.

!!! note
    The action never touches the manager's objects. When the manager does not apply the commit in time, the run fails
    with what the object reports; a resumed run finds the commit with `check` and waits again.

!!! note
    Without a webhook from the Git server, Argo CD notices a commit only when it next resolves the branch: after its
    reconciliation timeout (`timeout.reconciliation`, three minutes by default) and jitter (one minute), and once more
    the timeout when the refresh before read the branch from the repository server's cache of the remote's references,
    which lives as long. A commit pushed right after Argo CD applied the one before, as in consecutive steps, can go
    unseen for seven minutes with the defaults. Keep `timeout` above that, or configure the webhook.
