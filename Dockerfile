# The image of yoink (README.md): the release's linux/amd64 binary on an empty base, with the CA certificates of its build
# image and nothing else (no shell, no package manager). The binary is built by scripts/build_release.py, the script that builds
# the published binaries, with the same Go image's toolchain, so the image holds the binary the release publishes. The build
# image comes by digest from Docker Hub or the hosting's mirror of it, and the modules through the hosting's Go proxy (GOPROXY).
# A release tag vX.Y.Z pushes the image to $CONTAINER_REGISTRY_RELEASE/yoink:vX.Y.Z (.gitlab-ci.yml).

# the build image's registry: Docker Hub, or the hosting's mirror of it (build argument DOCKER_HUB_MIRROR, .gitlab-ci.yml)
ARG DOCKER_HUB_MIRROR=docker.io
FROM $DOCKER_HUB_MIRROR/library/golang:1.27.4@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666 AS build
ARG GOPROXY
ARG GOSUMDB
ARG GOFLAGS=-mod=readonly
ARG VERSION
# the commit names a build that is no release (scripts/build_release.py), so that this image holds the bytes of the
# snapshot build of the same commit wherever it is built (scripts/check_reproducible.py)
ARG SOURCE_COMMIT
ENV GOTOOLCHAIN=local
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/yoink ./cmd/yoink
COPY deploy/crds.go ./deploy/
COPY deploy/charts/yoink/files/crds ./deploy/charts/yoink/files/crds
COPY internal ./internal
COPY scripts/build_release.py scripts/check_licenses.py ./scripts/
COPY LICENSE NOTICE ./
RUN python3 scripts/build_release.py --only linux/amd64 --output /out --version "${VERSION#v}" --commit "${SOURCE_COMMIT}" \
 && mv /out/yoink_*_linux_amd64 /out/yoink
# fails the build if the binary does not start
RUN ["/out/yoink", "version"]
# fails the build if the binary lacks the CRDs it was generated with, which the coordinator checks the cluster's against
RUN /out/yoink crds > /dev/null
# every component's API requests by role with this version, which a deployment's pin step reads out of the image to
# check its roles against (README "Permissions")
RUN /out/yoink permissions > /out/permissions.yaml
# the licences and NOTICE texts of every module compiled into the binary, which go with it; fails on a licence that
# does not allow that (scripts/check_licenses.py)
RUN python3 scripts/check_licenses.py --packages ./cmd/yoink --notices /out/THIRD_PARTY_NOTICES

FROM scratch
ARG SOURCE_COMMIT
ARG VERSION
# the repository's address, the pipeline's CI_PROJECT_URL
ARG SOURCE_URL
LABEL org.opencontainers.image.source="${SOURCE_URL}" \
      org.opencontainers.image.revision="${SOURCE_COMMIT}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.title="yoink" \
      org.opencontainers.image.description="Backs up, copies, tests and restores a platform's data, as one static binary"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/yoink /yoink
COPY --from=build /out/permissions.yaml /permissions.yaml
COPY --from=build /out/THIRD_PARTY_NOTICES /THIRD_PARTY_NOTICES
COPY --from=build /src/LICENSE /src/NOTICE /
# a restore reads and writes only what it is given: the root file system can be mounted read-only
USER 10001:10001
ENTRYPOINT ["/yoink"]
