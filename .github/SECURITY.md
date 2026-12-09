# Security policy

## Overview

Yoink! holds the keys to restore a platform's data, so a weakness in it can expose or destroy that data. Report a
suspected vulnerability privately, so that it is fixed before it is publicly known.

## Report a vulnerability

Use GitHub's private vulnerability reporting: <https://github.com/yoink-backup/yoink/security/advisories/new>. Never
open a public issue, pull request or discussion for it. Include:

- the commit or build (`yoink version`) you tested;
- what an attacker can do, and which of the boundaries in [docs/security-model.md](../docs/security-model.md) it crosses;
- the steps to reproduce it, ideally on the kind lab of [docs/quickstart.md](../docs/quickstart.md).

The maintainers confirm your report within five working days, keep you informed while they fix it, and credit you in the
advisory unless you ask them not to.

## Supported versions

The project publishes builds of its main branch and has no releases yet. Fixes go into main, and the next build carries
them; run a current build.

## Scope

In scope is everything in this repository: the program, its image, the Helm chart and the shipped procedures. A
weakness in a hosting's own setup (its object storage, network or identity provider) is the hosting's; the hosting
contract ([docs/hosting-contract.md](../docs/hosting-contract.md)) says what Yoink! expects of it.
