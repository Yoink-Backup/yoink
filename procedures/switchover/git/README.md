# Git switchover action

## Overview

The recipe `switchover-git` declares the action `git-commit-and-wait`, which asks a configuration manager for a change
where the manager reads its desired state: it commits the change to the manager's Git repository and waits until the
manager reports it applied. The recipe is an example to change, not a part of Yoink!: the program knows nothing of Git
or of the managers it waits for. [Switchover actions](../README.md) covers what all switchover recipes share: how
actions are declared, their conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-git.yaml`](../../../deploy/charts/yoink/recipes/switchover-git.yaml) |
| Runtime `switchover-git` | The upstream Python image of the Debian variant that ships git (`python:3.15.2-trixie`), with [`git_change.py`](./git_change.py) and a copy of [`kube.py`](../kubernetes/kube.py). A replacement image must ship git |
| Requires | The recipe [`kubernetes-api`](../../kubernetes-api/README.md) |
| Unit tests | `tests/test_switchover_git.py` |

Use it for every change to something a GitOps controller or an infrastructure pipeline owns, such as an alias record
that moves traffic, a flag in a cluster's definition or a replica count. The owner would revert a patch of the live
object at its next sync.

## The action

`git-commit-and-wait` is `idempotent`. Of the manager's objects it writes only the annotation that asks the manager
to look at the repository now ([Refresh](#refresh)).

| Command | What it does |
| --- | --- |
| `run` | Commits the rendered template and waits ([What it does](#what-it-does)) |
| `check` | Exits 0 when `branch` holds the content and the manager reports it applied, so a resumed run does not commit twice |
| `undo` | Commits the earlier content, from `/work/record.json`, the same way (deleting a file the run created) and waits as `run` does. It refuses when someone changed the file after the run, because putting the old content back would overwrite their change |

| Binding | Format | Files |
| --- | --- | --- |
| `repository` | `git-https` (declared by this recipe) | `url` (the clone URL), `username`, `password` (a token that may push to the branches the action pushes to), optionally `apiToken` (the token that opens a review request, `password` when absent) |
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

## Example

A discard step of the end-to-end test's plan ([`e2e/testdata/fresh/plan.yaml`](../e2e/testdata/fresh/plan.yaml)): it
empties the file that declares the target's database and waits until the Argo CD Application `cluster` applied the
commit.

```yaml
- name: database
  type: action
  actionRef: git-commit-and-wait
  with:
    path: clusters/target/database.yaml
    template: "# discarded with the switchover's target\n"
    message: Discard the target's database
    waitResource: argoproj.io/applications
    waitNamespace: argocd
    waitName: cluster
    timeout: 5m
  bind: {repository: configRepository, api: targetApi}
  network: $(NETWORK)      # the test rig's network; network: default in a plan of yours
```

[Hold, restore, release](../../../docs/how-to/switchover/hold-writers.md#hold-restore-release) shows a step with a
review request.

## What it does

1. **Render.** It renders the template and compares it with the file on `branch`. If the file holds it already, it
   commits nothing.
2. **Commit.** Otherwise it writes `/work/record.json` with the file's earlier and new content, and then commits and
   pushes. A push that loses a race is rebased onto the moved branch and retried.
3. **Review**, with `reviewBranch`. It pushes there and waits until `branch` holds the content, which also works
   after a squash or rebase merge.
4. **Wait.** It waits until the object reports, in `revisionField`, the commit of `branch` that holds the change or a
   later commit: a manager that applied a newer commit has applied this change too. A field that holds a list counts
   when any of its commits does. Meanwhile it asks the manager to look at the repository now ([Refresh](#refresh)).

While the action waits, it prints what it waits for (the request to merge, or what the object reports) to standard
error, at once and then every minute; the run shows that output in the terminal. When the manager does not apply the
commit in time, the step fails with what the object reports; a resumed run finds the commit with `check` and waits
again.

### Refresh

A manager looks at its repository only every few minutes. Once `branch` holds the change, and again every minute while
it waits, the action annotates the object it waits for as the manager's own CLI does, so that the manager looks now:

| `waitResource` | Annotation | As |
| --- | --- | --- |
| `argoproj.io/applications` | `argocd.argoproj.io/refresh: normal` on the Application, which Argo CD removes when it refreshed | `argocd app get --refresh` |
| `kustomize.toolkit.fluxcd.io/kustomizations` | `reconcile.fluxcd.io/requestedAt: <time>` on the source that `spec.sourceRef` names (`GitRepository`, `OCIRepository` or `Bucket`) and on the Kustomization | `flux reconcile kustomization --with-source` |

The object of any other `waitResource` is only read. When the cluster refuses an annotation, the action prints why to
standard error and waits on; the `api` binding needs the right to patch the object (and the Kustomization's source)
for the refresh to work.

### Review requests

With `reviewRequest`, the action first opens the merge request (GitLab) or pull request (GitHub) of `reviewBranch`
into `branch`, through the forge's API. The summary's `request` is its URL.

| Part of the request | Comes from |
| --- | --- |
| Title | The commit message's first line |
| Labels | `reviewLabels` |
| Description | `reviewDescription` |
| Token | The repository binding's `apiToken`, else its `password`. It needs the right to open requests and set labels (GitLab: the `api` scope; GitHub: pull requests and issues, write) |

A resumed run finds the open request again, adds the labels it lacks and sets the description when it differs,
instead of opening a second one. Give the request the context a reviewer or a review bot needs, such as what the
steps before it did: a request without that context may be judged riskier than it is.

### Argo CD

- **Several sources.** An Application with several sources (`spec.sources`) has no `status.sync.revision` and reports
  one commit per source in `status.sync.revisions`, which the default field then reads. A source of another
  repository holds no commit of this one and does not count.
- **Without a webhook.** Argo CD notices a commit by itself only when it next resolves the branch: after its
  reconciliation timeout (`timeout.reconciliation`, three minutes by default) plus jitter (one minute), and after one
  more timeout when the preceding refresh read the branch from the repository server's cache of the remote's
  references, which the server keeps for the same time. The action's [refresh](#refresh) asks for a normal refresh at
  once and every minute, so Argo CD sees the commit at once, or within a minute after the repository server's cache of
  the remote's references expired when the first refresh read it.
