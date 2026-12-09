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

## Documentation

Every page has one purpose and the shape that goes with it. Decide the type before you write, and split a page that
needs two.

| Type | Answers | Lives in | Shape |
| --- | --- | --- | --- |
| Tutorial | "Teach me" | `docs/quickstart.md`, `docs/write-a-procedure.md` | What you have at the end, before you start, numbered steps with a result to check after each section, clean up, next steps. No options, no theory |
| How-to guide | "Help me do this now" | `docs/how-to/` | The goal as the title, before you start, numbered steps, if it fails, related. One goal per page, no field tables |
| Reference | "What exactly is it?" | `docs/reference/`, `docs/resources/`, the recipes | What the thing is, then facts in a fixed order as tables and listings. It describes and never instructs |
| Explanation | "Why, and how does it fit?" | `docs/concepts.md` and the pages beside it | Prose and figures. No steps to execute, no exhaustive tables |

In every page:

- The first paragraph says what the page is and who it is for.
- Every sentence is literally true. A page describes; a program or a person acts, and the sentence names which one.
- Address the reader as "you", write steps in the imperative, use the present tense and the active voice, and put a
  condition before its instruction.
- A thing has one name: workstation, restore test, reader, throwaway target, hosting, point, data set, store. `drill`
  appears only as the literal mode.
- State a fact once and link to it from elsewhere.
- An example either works with what the chart ships or contains everything it needs; a test holds the long ones to
  that.
- Prefer a table, a numbered list, a listing or a figure to a paragraph. Figures are hand-written SVG files in
  `docs/figures/`, since the site loads nothing from other hosts.

`scripts/build_site.py` builds the site and fails on a broken link, a missing anchor or a page the navigation lacks.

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
