# Releasing

## Overview

The project publishes snapshot builds of its `main` branch and has no releases yet. Every push to `main` runs every check
(`.github/workflows/ci.yml`) and then publishes, once per commit (`.github/workflows/publish.yml`):

| What | Where |
| --- | --- |
| The image of `yoink`: the linux/amd64 binary on an empty base, with `/LICENSE`, `/NOTICE` and `/THIRD_PARTY_NOTICES` | `ghcr.io/yoink-backup/yoink:main-<short commit>` and the moving tag `main` |
| The Helm chart (`deploy/charts/yoink`), version `0.0.0-main.g<short commit>` and appVersion `main-<short commit>`, which pins the snapshot's image by its digest | `oci://ghcr.io/yoink-backup/charts/yoink` |
| A CycloneDX SBOM of the program (`scripts/sbom.py`), from the build information of the very binary the image holds | the image's attestations, and the run's artifact |
| The build's provenance | the image's attestations |
| The binaries of every platform, their `SHA256SUMS` and the modules' notices (`scripts/check_licenses.py`) | the workflow run's artifact `yoink-0.0.0-main.g<short commit>`, kept 90 days |

The short commit is the first seven hex digits of the commit. A snapshot is no version: the program reports it as
`0.0.0-main.g<short commit>`. Deploy snapshots by digest, not by the moving tag `main`:

```shell
# the digest of a snapshot image, and the chart that deploys it
docker buildx imagetools inspect ghcr.io/yoink-backup/yoink:main-<short commit>
helm pull oci://ghcr.io/yoink-backup/charts/yoink --version 0.0.0-main.g<short commit>
# the SBOM and the provenance GitHub attested to the image
gh attestation verify oci://ghcr.io/yoink-backup/yoink:main-<short commit> --owner Yoink-Backup
```

Only the pipeline builds: no binary is built on a notebook for use or kept in Git. The build is reproducible (no cgo, no
build paths, no VCS stamp, the Go of the Dockerfile's pinned image, and a version that names the commit: a build that
is no release is `0.0.0-main.g<short commit>` wherever it is built), so a hosting's own pipeline that builds the image from
the same commit holds the same bytes as the snapshot. Every pull request's `the binary is reproducible`
(`scripts/check_reproducible.py`) builds the commit twice in other places and compares both with the image's `/yoink`,
and every snapshot attests its binaries' provenance, so a binary of any build of the commit is checked with:

```shell
gh attestation verify ./yoink --owner Yoink-Backup
```

## Versions

Releases will follow [semantic versioning](https://semver.org/) once the project tags its first one. Until then a
snapshot carries no compatibility promise beyond the backup format: the program warns about a backup in a newer format
than it reads and goes on, and it reads every format it ever wrote.

## The changelog

Every merge request that changes what the program does adds its entry as a fragment: one file `changelog.d/<short-slug>.md`,
named for the change (`step-logs.md`), that holds one bullet line in the style of `CHANGELOG.md`. It never edits
`CHANGELOG.md`, so merge requests that run side by side do not conflict there after each squash merge. `check-release` fails a
merge request whose fragment is named otherwise or holds anything but one line that starts with `- `.

Only the release merge request changes `CHANGELOG.md`: `scripts/changelog.py` moves the fragments into it and deletes them.

## The website

The website <https://yoink-backup.github.io/> is the repository's own Markdown: `docs/`, every procedure's `README.md`,
the project's files in `.github`, the changelog and the chart's values. Only its landing page (`site/`) is written for
it. `scripts/build_site.py` stages the pages, runs the generator of `tools/python/requirements-site.txt` with
`zensical.toml`, and fails on a link that leads nowhere, a page the navigation lacks or a file a page would load from
another host. Every pull request builds it (job `site`).

The repository `Yoink-Backup/yoink-backup.github.io` holds no page: its workflow checks out `main` of this repository,
runs the same build and publishes the result. The site therefore shows `main`, like the snapshot builds.

It publishes every hour, and at once when the workflow `publish` here asks it to after a push to `main`. That takes
the secret `WEBSITE_DISPATCH_TOKEN` in this repository: a fine-grained token for `Yoink-Backup/yoink-backup.github.io`
alone with the permission "Contents: read and write", which a repository dispatch needs. Without the secret the job
does nothing.

## The hosting's part

A hosting may also build the program in its own GitLab pipeline, for example to build only from its own mirrors.
The hosting runs `.gitlab-ci.yml` inside a CI configuration of its own: the project's CI/CD configuration file names the
hosting's file, which includes this repository's `.gitlab-ci.yml` at the pipeline's commit. So the repository names no
hosting, and the hosting changes its part without a merge request here. The hosting's file provides:

| What | Used by |
| --- | --- |
| `DOCKER_HUB_MIRROR`, `MCR_MIRROR`: the registries the job images and the build image are pulled from (Docker Hub's and mcr's addresses, or the hosting's mirrors of them) | every job, the images' `FROM` (build argument `DOCKER_HUB_MIRROR`) |
| The package proxies' settings (`GOPROXY`, `GOSUMDB`, `PIP_INDEX_URL` and the like) | the Go and Python jobs and the image builds |
| The template `.container-image`, which builds an image with BuildKit from `BUILD_IMAGE`, `BUILD_DOCKERFILE_DIR`, `BUILD_ARGS` and `BUILD_CACHE`, pushes only a protected release tag's, and `BUILD_CACHE_PREFIX`, below which the caches lie | `build-image`, `build-image-release` and their yoink-api twins |
| `BINARY_FORBIDDEN_NAMES`, `BINARY_ALLOWED_NAMES`: the names no binary may carry, and those below them it may | `scripts/check_public_binary.py` in every build job |
| `FORBIDDEN_TERMS`: the terms no tracked file may name | `scripts/check_terms.py` (job `terms`) |
| `REPORTED_TERMS`: the terms tracked files still name, listed without failing | `scripts/check_terms.py` (job `terms`) |
| `RELEASE_ID_TOKEN` and `REGISTRY_TOKEN_URL`, optional: an ID token for the registry and where it is exchanged, for the image's digest; `RELEASE_INSTALL_NOTE`, optional: how operators get the program | `release` |
| Jobs of its own, for example ones that publish a release elsewhere, which may make `release` wait for them | the tag pipeline |

The repository's scripts for such jobs take everything hosting-specific from the environment: `scripts/publish_release.py`
uploads a release's files to a file repository (`RELEASE_FILES_URL`, `RELEASE_DOWNLOAD_URL`, `RELEASE_TOKEN_URL`,
`RELEASE_ID_TOKEN`), and `scripts/collection_release.py` commits the binaries as Git LFS objects into a collection project
from which the hosting's tool installs programs on notebooks (`COLLECTION_PROJECT`, `COLLECTION_FOLDER`,
`COLLECTION_MERGE_LABEL`, `COLLECTION_TOKEN`), reading them from that file repository.

## What is public

Treat every binary as public: copies live on notebooks and offline media, outside the hosting's control, so assume it is
disassembled. So a binary holds nothing that must stay inside the hosting: no internal hostname, no key, no token, no customer's
data, and nothing that is only meant for staff. The program learns its stores, endpoints and credentials at run time. The provider's regions
and the backups' bucket layout are no secret. `scripts/check_public_tree.py`, `scripts/check_public_binary.py` and `check-release` enforce what a
machine can check; reviewers enforce the rest.

