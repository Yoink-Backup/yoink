# yoink

Read README.md and docs/releasing.md. The program is Go, the standard library first: Kubernetes through client-go, and another
module only where the project decided on one (an S3 client, or age, `filippo.io/age`, for the backups' encryption) and the
standard library cannot do it; no external CLI on the workstation. Yoink! publishes exactly one image, the program's: the
archive API server is its in-cluster command `yoink api` (internal/archive/archiveserver), built on `k8s.io/apiserver`,
which generates its schemas with `k8s.io/kube-openapi`'s openapi-gen. The scripts of the pipeline are typed Python,
standard library only, with tests.
No shell scripts: a CI job's script line starts one program.

- The binaries are public (docs/releasing.md "What is public"). Never put an operator's internal hostname, a bucket name that
  is not already public, a key, a token or a customer's data into the source, a default or a test fixture that ends up in a binary:
  the program learns its stores, endpoints and credentials at run time from its arguments, the backups' manifests and the
  operator. The module is named by its public repository, `github.com/Yoink-Backup/yoink`, which every binary carries.
  `scripts/check_public_binary.py` fails the build on an internal name or a private key in a binary.
  Its one exception is the platform's API group and label prefix `backup.yoink-backup.org`, which is no
  host, and below it exactly the archive API's group `archive.yoink-backup.org`, whose StepLogs
  the console reads; every other name below either stays refused.
- The program warns about a backup in a newer format and goes on; it never refuses to work for that reason. It has a test; never
  turn a warning into an error to get green.
- The program makes no network request of its own beyond the restore's own stores and APIs: no release check, no call-home, no
  telemetry, no update mechanism. The operator installs and updates it.
- The CRDs are generated: change the Go types and their kubebuilder markers in `internal/api/v1alpha2` and run
  `go generate ./internal/api/v1alpha2`; never edit `deploy/charts/yoink/files/crds` by hand (a test fails on drift).
- Tests first: reproduce a bug with a failing test before you fix it.
- All dependencies and build inputs are pinned immutably (go.sum, image digests, hash-locked
  Python). Take releases at least 14 days old (`pyproject.toml`'s `[tool.uv.pip]` and Renovate enforce it for Python).
- `gofmt`, `go vet`, `go tool staticcheck`, `go test -race ./...`, `ruff`, `mypy` and `pytest` pass before a pull request.
  Exported identifiers have doc comments.
- A pull request that changes what the program does adds one changelog fragment, `changelog.d/<short-slug>.md` with one bullet
  line in the style of CHANGELOG.md, and never edits CHANGELOG.md: only a release pull request does, with
  `scripts/changelog.py` (docs/releasing.md "The changelog").
- The documentation is precise in its wording: every sentence is literally true. A page describes, lists or shows, and
  only a program or a person runs, installs, restores or builds anything; a thing has one name (a restore test is never
  also a drill); a count matches what follows it; a pronoun has one possible referent. A reader who stumbles over a
  sentence that cannot be meant as written loses the content. A page is one of tutorial, how-to guide, reference or
  explanation and has that type's shape (.github/CONTRIBUTING.md "Documentation").
- Always open a pull request for repository changes and steward it through merge. Monitor checks and reviews, resolve failures,
  and verify the merged state unless the operator asks you to stop earlier.
- Never bypass review or rewrite a published version.
