# The PostgreSQL 17 runtime of the procedure postgres-logical (procedures/postgres/README.md): the upstream PostgreSQL
# image with a Python and the procedure's scripts in /procedure. Its build runs postgres17_smoke.py, which exercises the
# scripts with the image's own tools and the image as the recovery service's server, and fails the build if one fails.
# Built from the repository's root (docker build -f procedures/postgres/Dockerfile .), so it carries the project's
# licence and notice in /licenses beside the upstream images' own.

# the base images' registry: Docker Hub, or the hosting's mirror of it
ARG DOCKER_HUB_MIRROR=docker.io
FROM $DOCKER_HUB_MIRROR/library/python:3.15.2-slim-trixie@sha256:63bb298d2b7b88f176f51b5189f54ce6535c997682ea70885d2132f5d473a8a5 AS python
FROM $DOCKER_HUB_MIRROR/library/postgres:17.12-trixie@sha256:e711be2c7ff64c9eb8883fc87571621be6caa2f943d825a49e5d20ac5b0221d7

COPY --from=python /usr/local /opt/python
ENV PATH="/opt/python/bin:${PATH}" PYTHONDONTWRITEBYTECODE=1
COPY procedures/postgres/compare_relations.py procedures/postgres/postgres_snapshot.py /procedure/
COPY LICENSE NOTICE /licenses/

# Exercise the installed tools through the catalog's exact scripts: capture, restore and verify on a private socket, and
# the image as the recovery service's server with its own entrypoint, into which bootstrap and pg_restore restore.
RUN --mount=type=tmpfs,target=/work --mount=type=bind,source=procedures/postgres/postgres17_smoke.py,target=/smoke/postgres17_smoke.py \
    python3 -I /smoke/postgres17_smoke.py

# Procedure steps name their own command; a target service (runtime postgres-17-server) runs the image's server through
# the upstream entrypoint, which initializes PGDATA from POSTGRES_USER, POSTGRES_PASSWORD and POSTGRES_DB.
USER 10001:10001
ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["postgres"]
