# DNS switchover actions

## Overview

These actions wait for DNS answers and move one record. `dns-await` checks that resolvers answer what a cutover
expects; `dns-alias` points a record at another value with an RFC 2136 dynamic update. They run `dns.py`, which speaks
DNS over UDP and TCP with Python's standard library, in the upstream Python image of the other actions (see
[the conventions](../README.md#conventions)).

| Action | What it does | Changes | `check` | `undo` |
| --- | --- | --- | --- | --- |
| `dns-await` | Waits until every resolver answers a name and type with exactly the expected values | nothing | yes | no |
| `dns-alias` | Replaces the record set of one name and type by one value, with a signed update | the record | yes | yes |

Use `dns-alias` for a record that no controller of either cluster publishes and no configuration repository declares,
such as an alias that the owner of the traffic switch points at one cluster's name in a `fresh` cutover. A record that
a repository declares changes through that repository with `git-commit-and-wait`; a record that external-dns publishes
belongs to the cluster that runs it.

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

`dns-alias` takes the binding `key` of the format `dns-tsig` (declared in [`manifests.yaml`](./manifests.yaml)): the
files `name`, `algorithm` (`hmac-sha256` when absent; `hmac-sha224`, `hmac-sha384` and `hmac-sha512` also work) and
`secret` (base64). It checks the signature of the primary's answer with the same key.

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
