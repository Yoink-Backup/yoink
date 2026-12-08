# Kubernetes API recipe

## Overview

The recipe `kubernetes-api` declares how a step signs in to a Kubernetes API server: the binding format
`kubernetes-api`, one [ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md). It is an example
of a binding format, as every [recipe](../../docs/recipes.md) is an example, and the program knows nothing of it.

The recipes that reach a cluster build on it: [`cluster-state`](../cluster-state/README.md) and the switchover recipes
[`switchover-kubernetes`](../switchover/kubernetes/README.md), [`switchover-argo-cd`](../switchover/argo-cd/README.md),
[`switchover-crossplane`](../switchover/crossplane/README.md), [`switchover-flux`](../switchover/flux/README.md) and
[`switchover-git`](../switchover/git/README.md) name it in their `requires`.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/kubernetes-api.yaml`](../../deploy/charts/yoink/recipes/kubernetes-api.yaml) |

It embeds no script: the scripts that read the binding belong to the recipes that use it.

## Its resources

The recipe file declares one entry of `procedureCatalog`: the binding format `kubernetes-api`
([ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md)), under `sharedBindingFormats`. It has
a `description` and nothing else: no variables (`env`) and no other paths. A step that binds it finds the binding's
keys as files of `/bindings/<binding>`:

| Key | Holds |
| --- | --- |
| `server` | The API server's URL |
| `token` | A bearer token |
| `ca.crt` | The API server's CA certificate (PEM) |
| `expires` | Only for a token a switchover renews: when the current token expires |

Where the keys come from depends on who runs the step:

- **A backup's capture** gets `token` and `ca.crt` from a grant with an `apiServerToken`, as the recipe
  `cluster-state`'s grant `cluster-state-reader` gives them; the procedure names the server itself (its parameter
  `server`).
- **A restore test** gets all three from its recovery service's output, as the recipe `cluster-state`'s throwaway API
  server `empty-kubernetes-api` offers them.
- **A switchover or a replay** gets them from the directory you give with `--bind <binding>=<dir>`: the three files,
  or a `kubeconfig` whose user is an exec credential plugin, from which the program hands the step a token it renews,
  with `expires` beside it ([API bindings](../../docs/switchover.md#api-bindings)).

The scripts that read the binding, `cluster_state.py --credentials <dir>` and the switchover actions' shared
[`kube.py`](../switchover/kubernetes/kube.py), read `token` again for every request and, refused with 401 while
`expires` is there, wait for the renewed token.

## Customise it

A step whose tool reads its credentials from variables needs the format's `env`, which maps each variable to the key it
reads. Add it under the format's name; it merges into the recipe's entry, and the files stay where they are:

```yaml
procedureCatalog:
  sharedBindingFormats:
    kubernetes-api:
      env: {<variable>: server, <variable>: token}
```

A tool that needs another layout, such as a kubeconfig file, is better served by a binding format of its own name,
so that the recipes that build on `kubernetes-api` keep the layout their scripts read.

## Install

The chart installs the recipe by default. It requires no other recipe. To opt out, set
`recipes.kubernetes-api.enabled: false` together with every recipe that requires it (`cluster-state`,
`switchover-kubernetes`, `switchover-argo-cd`, `switchover-crossplane`, `switchover-flux` and `switchover-git`); the
chart fails while one of them is still enabled. See [Recipes](../../docs/recipes.md) for
how to change an entry key by key or copy a recipe.
