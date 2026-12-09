# Releasing

## Overview

This page tells maintainers what the project publishes, where, and how to check it. The project publishes snapshot
builds of its `main` branch and has no releases yet. On every push to `main` one workflow runs the checks
(`.github/workflows/ci.yml`) and another publishes, once per commit (`.github/workflows/publish.yml`):

| What | Where |
| --- | --- |
| The image of `yoink`: the linux/amd64 binary on an empty base, with `/LICENSE`, `/NOTICE` and `/THIRD_PARTY_NOTICES` | `ghcr.io/yoink-backup/yoink:main-<short commit>` and the moving tag `main` |
| The Helm chart (`deploy/charts/yoink`), version `0.0.0-main.g<short commit>` and appVersion `main-<short commit>`, which pins the snapshot's image by its digest | `oci://ghcr.io/yoink-backup/charts/yoink` |
| A CycloneDX SBOM of the program (`scripts/sbom.py`), from the build information of the very binary the image holds | The image's attestations, and the run's artifact |
| The build's provenance | The image's attestations |
| The binaries of every platform, their `SHA256SUMS` and the modules' notices (`scripts/check_licenses.py`) | The workflow run's artifact `yoink-0.0.0-main.g<short commit>`, kept 90 days |

The short commit is the first seven hex digits of the commit. A snapshot is no release: the program reports its version
as `0.0.0-main.g<short commit>`.

## Use a snapshot

Deploy snapshots by digest, not by the moving tag `main`:

```shell
# the digest of a snapshot image, and the chart that deploys it
docker buildx imagetools inspect ghcr.io/yoink-backup/yoink:main-<short commit>
helm pull oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit>
# the SBOM and the provenance GitHub attested to the image
gh attestation verify oci://ghcr.io/yoink-backup/yoink:main-<short commit> --owner Yoink-Backup
# a binary of any build of the commit
gh attestation verify ./yoink --owner Yoink-Backup
```

Only a pipeline builds: no binary is built on a workstation for use or kept in Git.

The build is reproducible, so a hosting's own pipeline that builds the image from the same commit produces the same
bytes as the snapshot holds:

- no cgo, no build paths, no VCS stamp;
- the Go of the Dockerfile's pinned image;
- a version that names the commit: a build that is no release is `0.0.0-main.g<short commit>` wherever it is built.

Every pull request's check `the binary is reproducible` (`scripts/check_reproducible.py`) builds the commit twice, in
two checkouts at different paths, and compares both builds with the image's `/yoink`. The provenance of every
snapshot's binaries is attested, which is what the last command above checks.

## Versions

Releases will follow [semantic versioning](https://semver.org/) once the project tags its first one. Until then a
snapshot carries no compatibility promise beyond the backup format: the program warns about a backup in a newer format
than it reads and goes on, and it reads every format it ever wrote.

## The changelog

Every pull request that changes what the program does adds its entry as a fragment: one file
`changelog.d/<short-slug>.md`, named for the change, that holds one bullet line in the style of `CHANGELOG.md`. For
example, `changelog.d/account-menu-height.md`:

```text
- The account menu scrolls within short screens so expanded permissions and appearance settings stay reachable.
```

| Rule | Why |
| --- | --- |
| A pull request never edits `CHANGELOG.md` | Pull requests that are open at the same time do not conflict there after each squash merge |
| The fragment is named as above and holds nothing but one line that starts with `- ` | `check-release` fails a pull request otherwise |
| Only the release pull request changes `CHANGELOG.md` | `scripts/changelog.py` moves the fragments into it and deletes them |

## The website

The website <https://yoink-backup.github.io/> is built from the repository's own Markdown on `main`, the branch of the
snapshot builds.

| Part | What |
| --- | --- |
| Pages | `docs/`, every procedure's `README.md`, the project's files in `.github`, the changelog and the chart's values |
| Landing page | `site/`, the only part written for the website |
| Build | `scripts/build_site.py` stages the pages and runs the generator of `tools/python/requirements-site.txt` with `zensical.toml` |
| Checks | The build fails on a link that leads nowhere, a page the navigation lacks or a file a page would load from another host. Every pull request builds it (job `site`) |
| Publishing | The repository `Yoink-Backup/yoink-backup.github.io` holds no page: its workflow checks out `main` of this repository, runs the same build and publishes the result |

The website's workflow publishes every hour, and at once when the workflow `publish` here asks it to after a push to
`main`. Asking takes the secret `WEBSITE_DISPATCH_TOKEN` in this repository: a fine-grained token for
`Yoink-Backup/yoink-backup.github.io` alone with the permission "Contents: read and write", which a repository
dispatch needs. Without the secret the job does nothing.

## The hosting's part

A hosting may also build the program in its own GitLab pipeline, for example to build only from its own mirrors.
The project's CI/CD configuration file names the hosting's file, which includes this repository's `.gitlab-ci.yml` at
the pipeline's commit. So the repository names no hosting, and the hosting changes its part without a pull request
here. The hosting's file provides:

| What | Used by |
| --- | --- |
| `DOCKER_HUB_MIRROR`, `MCR_MIRROR`: the registries the job images and the build image are pulled from (Docker Hub's and mcr's addresses, or the hosting's mirrors of them) | Every job, the images' `FROM` (build argument `DOCKER_HUB_MIRROR`) |
| The package proxies' settings (`GOPROXY`, `GOSUMDB`, `PIP_INDEX_URL` and the like) | The Go and Python jobs and the image builds |
| The template `.container-image`, which builds an image with BuildKit from `BUILD_IMAGE`, `BUILD_DOCKERFILE_DIR`, `BUILD_ARGS` and `BUILD_CACHE`, pushes only a protected release tag's, and `BUILD_CACHE_PREFIX`, below which the caches lie | `build-image` and `build-image-release` |
| `BINARY_FORBIDDEN_NAMES`, `BINARY_ALLOWED_NAMES`: the names no binary may carry, and those below them it may | `scripts/check_public_binary.py` in every build job |
| `FORBIDDEN_TERMS`: the terms no tracked file may name | `scripts/check_terms.py` (job `terms`) |
| `REPORTED_TERMS`: the terms tracked files still name, listed without failing | `scripts/check_terms.py` (job `terms`) |
| `RELEASE_ID_TOKEN` and `REGISTRY_TOKEN_URL`, optional: an ID token for the registry and where it is exchanged, for the image's digest; `RELEASE_INSTALL_NOTE`, optional: how operators get the program | `release` |
| Jobs of its own, for example ones that publish a release elsewhere, which may make `release` wait for them | The tag pipeline |

The repository's scripts for such jobs take everything hosting-specific from the environment:

| Script | What it does | Variables |
| --- | --- | --- |
| `scripts/publish_release.py` | Uploads a release's files to a file repository | `RELEASE_FILES_URL`, `RELEASE_DOWNLOAD_URL`, `RELEASE_TOKEN_URL`, `RELEASE_ID_TOKEN` |
| `scripts/collection_release.py` | Commits the binaries, read from that file repository, as Git LFS objects into a collection project from which the hosting's tool installs programs on workstations | `COLLECTION_PROJECT`, `COLLECTION_FOLDER`, `COLLECTION_MERGE_LABEL`, `COLLECTION_TOKEN` |

## What is public

Treat every binary as public: copies are kept on workstations and offline media, outside the hosting's control, so
assume that each is disassembled.

A binary holds nothing that must stay inside the hosting:

- no internal hostname;
- no key and no token;
- no customer's data;
- nothing that is only meant for staff.

The program learns its stores, endpoints and credentials at run time. The provider's regions and the backups' bucket
layout are no secret. `scripts/check_public_tree.py`, `scripts/check_public_binary.py` and `check-release` enforce
what a machine can check; reviewers enforce the rest.
