# The kind lab's object storage (tests/lab/fakes3), built from the repository's root.
# the build image's registry: Docker Hub, or the hosting's mirror of it (build argument DOCKER_HUB_MIRROR)
ARG DOCKER_HUB_MIRROR=docker.io
FROM $DOCKER_HUB_MIRROR/library/golang:1.27.4@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666 AS build
ARG GOPROXY
ARG GOSUMDB
ENV GOTOOLCHAIN=local CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
COPY internal ./internal
COPY tests/lab/fakes3 ./tests/lab/fakes3
RUN go build -o /out/fakes3 ./tests/lab/fakes3

FROM scratch
COPY --from=build /out/fakes3 /fakes3
USER 10001:10001
ENTRYPOINT ["/fakes3"]
