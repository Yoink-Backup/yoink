# Contributing

## Overview

Contributions are welcome: bug reports, fixes, procedures for more kinds of data, documentation. This page says how a
change is merged. Read [GOVERNANCE.md](GOVERNANCE.md) for who decides, and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md),
which applies to every space of the project.

## Before you start

- Open an issue first for anything larger than a fix, such as a new resource kind or a change to the backup format,
  so that the design is agreed before you build it.
- Report a security issue privately, never in an issue ([SECURITY.md](SECURITY.md)).

## Development

The program is Go, standard library first; Kubernetes through client-go. The scripts of the pipeline are typed Python,
standard library only, with tests. See [AGENTS.md](../AGENTS.md) for the rules the code follows.

```shell
go test -race ./...                  # the unit tests
go vet ./... && go tool staticcheck ./...
python3 -m pip install --require-hashes --no-deps -r tools/python/requirements-dev.txt
ruff format --check . && ruff check . && mypy scripts tests && pytest --ignore=tests/browser
python3 scripts/check_public_tree.py # nothing of one operator's internals in the tree
python3 scripts/check_licenses.py    # every module's licence is allowed
```

With the kind lab of [docs/quickstart.md](../docs/quickstart.md) you run the whole platform on your workstation.

## Pull requests

- Write the test first: a bug gets a test that fails before the fix, a feature tests of its behaviour.
- One change per pull request. A change to what the program does adds a changelog fragment
  `changelog.d/<short-slug>.md` with one bullet line, and never edits `CHANGELOG.md`.
- Keep the repository neutral: no operator's hostnames, buckets, regions, tickets, people or credentials in code, tests,
  docs or CI. Use the reserved example names (`example.com`, `*.example`, `region-a`). `scripts/check_public_tree.py` fails
  the build otherwise.
- New dependencies need a reason in the pull request, a licence `scripts/check_licenses.py` allows, and a version at least
  14 days old.
- Every commit carries a `Signed-off-by` line (`git commit -s`): you certify the
  [Developer Certificate of Origin](https://developercertificate.org/) for it. The DCO check refuses commits without one.

## Licence

Yoink! is licensed under the [Apache License 2.0](../LICENSE). By contributing you agree that your contribution is licensed
under it too.
