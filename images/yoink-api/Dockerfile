# The image of yoink-api, the backup platform's archive API server (cmd/yoink-api, internal/archive/archiveserver): its
# linux/amd64 binary on an empty base, with the CA certificates of its build image and nothing else. It is built apart from
# yoink, whose binaries are public, so that program carries none of the API server's code. Its build context is the
# repository's root; the build image comes by digest from Docker Hub or the hosting's mirror of it, and the modules
# through the hosting's Go proxy (GOPROXY). A release tag vX.Y.Z pushes the image to $CONTAINER_REGISTRY_RELEASE/yoink-api:vX.Y.Z
# (.gitlab-ci.yml, build-image-yoink-api).

# the build image's registry: Docker Hub, or the hosting's mirror of it (build argument DOCKER_HUB_MIRROR, .gitlab-ci.yml)
ARG DOCKER_HUB_MIRROR=docker.io
FROM $DOCKER_HUB_MIRROR/library/golang:1.27.4@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666 AS build
ARG GOPROXY
ARG GOSUMDB
ARG GOFLAGS=-mod=readonly
ARG VERSION
ENV GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=linux GOARCH=amd64
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd ./cmd
COPY internal ./internal
COPY scripts/check_licenses.py ./scripts/
COPY LICENSE NOTICE ./
# the same reproducible build as the release's (scripts/build_release.py): no build paths, no VCS stamp, no build ID
RUN go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= -X main.version=${VERSION#v}" -o /out/yoink-api ./cmd/yoink-api
# fails the build if the binary does not start
RUN ["/out/yoink-api", "--help"]
# every component's API requests by role with this version, the same document as yoink's image holds (README
# "Permissions")
RUN /out/yoink-api permissions > /out/permissions.yaml
# the licences and NOTICE texts of every module compiled into the binary (scripts/check_licenses.py)
RUN python3 scripts/check_licenses.py --packages ./cmd/yoink-api --notices /out/THIRD_PARTY_NOTICES

FROM scratch
ARG SOURCE_COMMIT
ARG VERSION
# the repository's address, the pipeline's CI_PROJECT_URL
ARG SOURCE_URL
LABEL org.opencontainers.image.source="${SOURCE_URL}" \
      org.opencontainers.image.revision="${SOURCE_COMMIT}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.title="yoink-api" \
      org.opencontainers.image.description="Serves the backup platform's kept step logs and recovery points as an aggregated Kubernetes API"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/yoink-api /yoink-api
COPY --from=build /out/permissions.yaml /permissions.yaml
COPY --from=build /out/THIRD_PARTY_NOTICES /THIRD_PARTY_NOTICES
COPY --from=build /src/LICENSE /src/NOTICE /
USER 10001:10001
ENTRYPOINT ["/yoink-api"]
