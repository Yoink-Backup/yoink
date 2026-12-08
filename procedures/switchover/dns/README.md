# DNS switchover actions

## Overview

The recipe `switchover-dns` declares actions that wait for DNS answers and move one record. `dns-await` checks that
resolvers answer what a cutover expects; `dns-alias` points a record at another value with an RFC 2136 dynamic update.
It is an example of the [SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md) mechanism, declared
exactly as you would declare your own: a starting point to change, not a part of Yoink!
([Recipes](../../../docs/recipes.md)). The program knows none of these actions.

The actions run `dns.py`, which speaks DNS over UDP and TCP with Python's standard library, in the upstream Python
image of the other actions, and write their summary to `/work/out/summary.json` (see
[the conventions](../README.md#conventions)). They reach no Kubernetes API, so the runtime carries no `kube.py`.

| Definition | Where |
| --- | --- |
| The recipe | [`deploy/charts/yoink/recipes/switchover-dns.yaml`](../../../deploy/charts/yoink/recipes/switchover-dns.yaml) |
| Script of the runtime `switchover-dns` | [`dns.py`](./dns.py) |

| Action | What it does | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- |
| `dns-await` | Waits until every resolver answers a name and type with exactly the expected values | nothing | yes | no |
| `dns-alias` | Replaces the record set of one name and type by one value, with a signed update | the record | yes | yes |

Use `dns-alias` for a record that no controller of either cluster publishes and no configuration repository declares,
such as an alias that the owner of the traffic switch points at one cluster's name in a `fresh` cutover. A record that
a repository declares changes through that repository with `git-commit-and-wait`; a record that external-dns publishes
belongs to the cluster that runs it.

## Its resources

The recipe file declares these entries of `procedureCatalog`, in this order.

1. **Binding format** `dns-tsig` ([ClusterBindingFormat](../../../docs/resources/clusterbindingformat.v1alpha2.md)).
   A TSIG key (RFC 8945) for dynamic updates, as files of `/bindings/<binding>`: `name` (the key's name), `algorithm`
   (`hmac-sha256` when absent; `hmac-sha224`, `hmac-sha384` and `hmac-sha512` also work) and `secret` (base64).
2. **Action** `dns-await` ([SwitchoverAction](../../../docs/resources/switchoveraction.v1alpha2.md)). Runs
   `dns.py await`: waits until every resolver answers the name and type with exactly the expected values. It has no
   binding. Its `check` is the same command with `--timeout 0s`, so a step that already took effect is not run again.
   It is `idempotent`.
3. **Action** `dns-alias`. Runs `dns.py alias run`: replaces the record set with one value in one update to the zone's
   primary, signed with the TSIG key of its binding `key` (`dns-tsig`), as described
   [below](#how-dns-alias-avoids-lost-updates). Its `check` (`alias check`) passes when the primary answers the value;
   its `undo` (`alias undo`, with the same key) puts the earlier record set back from `/work/record.json`. It is
   `idempotent`.
4. **Runtime** `switchover-dns` ([ClusterBackupRuntime](../../../docs/resources/clusterbackupruntime.v1alpha2.md)).
   The upstream Python image (`python:3.15.2-slim-trixie`, the image of the `cluster-state` procedure) by digest, from
   Docker Hub with the recovery bundle as a second source, with `dns.py` at `/procedure`.

## Parameters and bindings


| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| `dns-await` | `name`, `type` | required, `A` | The name and type to ask: `A`, `AAAA`, `CNAME` or `TXT`; another type than `CNAME` follows CNAMEs |
| | `expect` | required | The values every resolver must answer, all of them and no other |
| | `resolvers` | required | `<address>[:<port>]` of each resolver |
| | `timeout` | `10m` | How long to wait |
| `dns-alias` | `server` | required | `<address>[:<port>]` of the zone's primary |
| | `zone`, `name`, `type` | required, required, `CNAME` | The record set to replace |
| | `value`, `ttl` | required, `"300"` | Its one new value and its TTL in seconds |

`dns-alias` takes the binding `key` of the format `dns-tsig`, which the recipe declares (see
[Its resources](#its-resources)). It checks the signature of the primary's answer with the same key.

Run both where the servers are reachable, with `network: default` in the plan step, or `where: target` for resolvers
inside a cluster.

## How `dns-alias` avoids lost updates

1. It reads the record set from the primary over TCP. If the set already holds exactly the value, it changes nothing.
2. It writes `/work/record.json`: the record set before, its TTL and the value it sets.
3. It sends one update with a prerequisite: the record set still holds exactly what it read (or does not exist, when
   it did not). If someone changed the record in between, the primary refuses the update and the step fails.

`undo` puts the record set back the same way, with the prerequisite that it still holds the value the run set. It
refuses to overwrite a change that someone made after the run, and removes a record that the run created.

!!! note
    `dns-await` asks each resolver with recursion desired and reads the answer it gets. Ask the zone's authoritative
    servers to see the change at once; ask caching resolvers only with a timeout longer than the record's old TTL.

## Customise it

- Keep or move the image's digest in `sharedRuntimes.switchover-dns`, and point its registry at your mirror of Docker
  Hub if you run one.
- Change a parameter's default key by key, such as `dns-await`'s `timeout` or `dns-alias`'s `type` and `ttl`; a plan's
  step sets a parameter for one step with `with`.

To change the script, change it here and copy it into the recipe file.

## Install

The chart installs the recipe by default. Opt out with `recipes.switchover-dns.enabled: false`. It requires no other
recipe. See [Recipes](../../../docs/recipes.md) for how entries of your values merge over the recipe's and how to copy
it.

!!! note
    `procedure_test.go` checks that the recipe's copy of `dns.py` equals this file and that every action is valid, and
    with `YOINK_PROCEDURE_IMAGES=1` runs the actions in the runtime's image against an authoritative BIND server
    serving the zone of `testdata`. The script's unit tests are `tests/test_switchover_dns.py`.
