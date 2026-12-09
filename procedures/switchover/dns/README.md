# DNS switchover actions

## Overview

The recipe `switchover-dns` declares actions that wait for DNS answers and replace one record set. The recipe is an
example to change, not a part of Yoink!: the program knows none of these actions.
[Switchover actions](../README.md) covers what all switchover recipes share: how actions are declared, their
conventions, how to install and change a recipe, and the recipes' tests.

| | |
| --- | --- |
| Recipe | [`deploy/charts/yoink/recipes/switchover-dns.yaml`](../../../deploy/charts/yoink/recipes/switchover-dns.yaml) |
| Runtime `switchover-dns` | The upstream Python image, with [`dns.py`](./dns.py), which speaks DNS over UDP and TCP with Python's standard library |
| Requires | No other recipe: the actions reach no Kubernetes API |
| Unit tests | `tests/test_switchover_dns.py`; the image test runs against an authoritative BIND server serving the zone of `testdata` |

## Actions

Both are `idempotent`.

| Action | What it does | Binding | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- | --- |
| `dns-await` | Waits until every resolver answers a name and type with exactly the expected values | none | nothing | yes | no |
| `dns-alias` | Replaces the record set of one name and type by one value, in one RFC 2136 update to the zone's primary, signed with a TSIG key | `key` (`dns-tsig`) | the record | yes: the primary answers the value | yes, with the same key |

The recipe declares the binding format `dns-tsig`: a TSIG key (RFC 8945) for dynamic updates.

| File of `/bindings/<binding>` | What it holds |
| --- | --- |
| `name` | The key's name |
| `algorithm` | `hmac-sha256` when absent; `hmac-sha224`, `hmac-sha384` and `hmac-sha512` also work |
| `secret` | The key, base64 |

## Parameters

| Action | Parameter | Default | Meaning |
| --- | --- | --- | --- |
| `dns-await` | `name`, `type` | required, `A` | The name and type to ask: `A`, `AAAA`, `CNAME` or `TXT`; a query for another type than `CNAME` follows CNAMEs |
| | `expect` | required | The values every resolver must answer, all of them and no other |
| | `resolvers` | required | `<address>[:<port>]` of each resolver |
| | `timeout` | `10m` | How long to wait |
| `dns-alias` | `server` | required | `<address>[:<port>]` of the zone's primary |
| | `zone`, `name`, `type` | required, required, `CNAME` | The record set to replace; `type` is `A`, `AAAA`, `CNAME` or `TXT` |
| | `value`, `ttl` | required, `"300"` | The record set's one new value and its TTL in seconds |

Run both where the servers are reachable, with `network: default` in the plan step, or `where: target` for resolvers
inside a cluster.

## Example

Two steps of the end-to-end test's plan ([`e2e/testdata/fresh/plan.yaml`](../e2e/testdata/fresh/plan.yaml)): the
first points the shop's alias at the target's name in `activate`, the second checks the answer in `verify`.

```yaml
- name: shop-alias
  type: action
  actionRef: dns-alias
  with: {server: "$(DNS)", zone: example.test, name: shop.example.test, type: CNAME, value: shop-target.example.test, ttl: "30"}
  bind: {key: dnsKey}
  network: $(NETWORK)      # $(DNS) and $(NETWORK) are the test rig's server and network
- name: shop-alias-answers
  type: action
  actionRef: dns-await
  with: {name: shop.example.test, type: CNAME, expect: [shop-target.example.test], resolvers: ["$(DNS)"], timeout: 1m}
  network: $(NETWORK)
```

The plan declares the key as `{name: dnsKey, formatRef: dns-tsig}` under `bindings`.

## Which records `dns-alias` is for

| The record | How it changes |
| --- | --- |
| No controller of either cluster publishes it and no configuration repository declares it, such as an alias that the owner of the traffic switch points at one cluster's name in a `fresh` cutover | With `dns-alias` |
| A repository declares it | Through that repository, with `git-commit-and-wait` |
| external-dns publishes it | Not with `dns-alias`: the record belongs to the cluster that runs external-dns |

## How `dns-alias` avoids lost updates

1. It reads the record set from the primary over TCP. If the set already holds exactly the value, it changes nothing.
2. It writes `/work/record.json`: the record set before, its TTL and the value it sets.
3. It sends one update with a prerequisite: the record set still holds exactly what it read (or does not exist, when
   it did not). If someone changed the record in between, the primary refuses the update and the step fails.

It checks the signature of the primary's answer with the same key.

`undo` puts the record set back the same way, with the prerequisite that it still holds the value the run set. It
refuses to overwrite a change that someone made after the run, and removes a record that the run created.

!!! note
    `dns-await` asks each resolver with recursion desired and reads the answer it gets. Ask the zone's authoritative
    servers to see the change at once; ask caching resolvers only with a timeout longer than the record's old TTL.
