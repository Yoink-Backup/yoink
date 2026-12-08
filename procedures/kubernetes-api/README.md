# Kubernetes API recipe

## Overview

The recipe `kubernetes-api` declares how a step signs in to a Kubernetes API server: the binding format
`kubernetes-api`. It backs up nothing itself: the recipes that reach a cluster build on it. It is an example of a
binding format, as every [recipe](../../docs/recipes.md) is an example, and the program knows nothing of it.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/kubernetes-api.yaml`](../../deploy/charts/yoink/recipes/kubernetes-api.yaml) |

It embeds no script: the scripts that read the binding belong to the recipes that use it. These name it in their
`requires`:

- [`cluster-state`](../cluster-state/README.md)
- [`switchover-kubernetes`](../switchover/kubernetes/README.md)
- [`switchover-argo-cd`](../switchover/argo-cd/README.md)
- [`switchover-crossplane`](../switchover/crossplane/README.md)
- [`switchover-flux`](../switchover/flux/README.md)
- [`switchover-git`](../switchover/git/README.md)

## What it does

The recipe has no phases and no steps. A step that binds the format finds the binding's keys as files of
`/bindings/<binding>`:

| Key | Holds |
| --- | --- |
| `server` | The API server's URL |
| `token` | A bearer token |
| `ca.crt` | The API server's CA certificate (PEM) |
| `expires` | Only for a token a switchover renews: when the current token expires |

Where the keys come from depends on who runs the step:

| Who runs the step | Where the keys come from |
| --- | --- |
| A backup's capture | `token` and `ca.crt` from a grant with an `apiServerToken`, as the recipe `cluster-state`'s grant `cluster-state-reader` gives them. The procedure names the server itself (its parameter `server`) |
| A restore test | All three from its recovery service's output, as the recipe `cluster-state`'s throwaway API server `empty-kubernetes-api` offers them |
| A switchover or a replay | The directory you give with `--bind <binding>=<dir>`: the three files, or a `kubeconfig` whose user is an exec credential plugin, from which the program hands the step a token it renews, with `expires` beside it ([API bindings](../../docs/switchover.md#api-bindings)) |

The scripts that read the binding are `cluster_state.py --credentials <dir>` and the switchover actions' shared
[`kube.py`](../switchover/kubernetes/kube.py).

## Install

The chart installs the recipe by default, so installing the chart installs it. It requires no other recipe:

```shell
helm upgrade --install yoink oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit> \
  --namespace yoink-system --create-namespace --values <your-values.yaml>
```

To opt out, set `recipes.kubernetes-api.enabled: false` together with every recipe that requires it. The chart fails
while one of them is still enabled. [Recipes](../../docs/recipes.md) explains how to change an entry key by key or
copy a recipe.

## Its declaration

The recipe file declares one entry of `procedureCatalog`, a
[ClusterBindingFormat](../../docs/resources/clusterbindingformat.v1alpha2.md). It has a `description` and nothing
else: no variables (`env`) and no other paths.

```yaml
procedureCatalog:
  sharedBindingFormats:
    kubernetes-api:
      description: >-
        The keys server, token and ca.crt as files of /bindings/<binding>, which cluster_state.py --credentials reads. A
        switchover also takes the binding as the one key kubeconfig, whose current context's user is an exec credential
        plugin (client.authentication.k8s.io, such as an OIDC login): it hands each step server, ca.crt, a token valid
        now and expires (when that token expires), and renews token and expires before the token expires for as long as
        the step runs. A step reads token again for every request and, refused with 401 while expires is there, waits for
        the renewed token.
```

## Adapt it to your hosting

A step whose tool reads its credentials from variables needs the format's `env`, which maps each variable to the key
it reads. Add it under the format's name. It merges into the recipe's entry, and the files stay where they are:

```yaml
procedureCatalog:
  sharedBindingFormats:
    kubernetes-api:
      env: {<variable>: server, <variable>: token}
```

A tool that needs another layout, such as a kubeconfig file, is better served by a binding format of its own name, so
that the recipes that build on `kubernetes-api` keep the layout their scripts read.

## How it is tested

The recipe has no test of its own: the tests of the recipes that require it use the format.
