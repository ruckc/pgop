# pgBackRest images used by pgop for physical backups (see docs/user-guide/backups.md).
#
# One Dockerfile, one pinned pgBackRest build, two targets:
#
#   --target pgbackrest  ghcr.io/ruckc/pgop-pgbackrest:<PGBACKREST_VERSION>
#                        Runs the backup and restore Jobs.
#   --target postgres    ghcr.io/ruckc/pgop-postgres:<PG_MAJOR>-<PGBACKREST_VERSION>
#                        The official postgres image plus the same pgBackRest
#                        binary, for Clusters with physical backups (WAL
#                        archiving and the pgBackRest TLS server).
#
# The Job and the PostgreSQL pod must run the same pgBackRest version (its
# remote protocol is version-locked), so both copy the binary built by the
# builder stage. Bump PGBACKREST_VERSION and PGBACKREST_SHA256 together, and
# update pgbackrestVersion in internal/controller/pgbackrest.go to match.
#
# Base images are pinned by digest (Dependabot bumps them); one stage per
# supported PostgreSQL major, selected with --build-arg PG_MAJOR. pgop only
# swaps Debian-trixie official images for these (same libc and collations).

ARG PG_MAJOR=18

FROM postgres:19-trixie@sha256:4ea94de574c17f0372722806c949757050fbb1cd7648410fe45d6bba275cc00e AS postgres-base-16
FROM postgres:19-trixie@sha256:4ea94de574c17f0372722806c949757050fbb1cd7648410fe45d6bba275cc00e AS postgres-base-17
FROM postgres:19-trixie@sha256:4ea94de574c17f0372722806c949757050fbb1cd7648410fe45d6bba275cc00e AS postgres-base-18

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS builder

ARG PGBACKREST_VERSION=2.60.1
ARG PGBACKREST_SHA256=9a8aaf770e5e57c18426d5c2fa34e749db1ecb2d56979bf064550d5493a2df55

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl gcc meson ninja-build pkg-config python3-yaml \
      libbz2-dev liblz4-dev libpq-dev libssh2-1-dev libssl-dev libxml2-dev libzstd-dev zlib1g-dev \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /src
RUN curl -fsSL -o pgbackrest.tar.gz \
      "https://github.com/pgbackrest/pgbackrest/archive/release/${PGBACKREST_VERSION}.tar.gz" \
 && echo "${PGBACKREST_SHA256}  pgbackrest.tar.gz" | sha256sum -c - \
 && tar xzf pgbackrest.tar.gz --strip-components=1 \
 && meson setup build --buildtype=release -Dlibsystemd=disabled \
 && ninja -C build \
 && install -D -m 0755 build/src/pgbackrest /out/usr/bin/pgbackrest \
 && /out/usr/bin/pgbackrest version

# The runtime stages install the libraries pgBackRest links against (Debian
# trixie package names; the postgres image is trixie-based as well).

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS pgbackrest

ARG PGBACKREST_VERSION=2.60.1
LABEL org.opencontainers.image.title="pgop-pgbackrest" \
      org.opencontainers.image.description="pgBackRest ${PGBACKREST_VERSION} for pgop backup and restore Jobs" \
      org.opencontainers.image.source="https://github.com/ruckc/pgop" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${PGBACKREST_VERSION}"

RUN apt-get update \
 && apt-get upgrade -y --no-install-recommends \
 && apt-get install -y --no-install-recommends \
      ca-certificates libbz2-1.0 liblz4-1 libpq5 libssh2-1t64 libssl3t64 libxml2 libzstd1 zlib1g \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd -g 999 postgres \
 && useradd -u 999 -g 999 -d /var/lib/pgbackrest -m -s /usr/sbin/nologin postgres \
 && install -d -o 999 -g 999 -m 0750 /etc/pgbackrest /var/log/pgbackrest /var/spool/pgbackrest /tmp/pgbackrest

COPY --from=builder /out/usr/bin/pgbackrest /usr/bin/pgbackrest
RUN pgbackrest version

# Same uid/gid as the postgres user of the official postgres image, so a
# restore Job writes the data directory with the ownership PostgreSQL expects.
USER 999:999
CMD ["pgbackrest", "version"]

FROM postgres-base-${PG_MAJOR} AS postgres

ARG PGBACKREST_VERSION=2.60.1
LABEL org.opencontainers.image.title="pgop-postgres" \
      org.opencontainers.image.description="Official postgres image with pgBackRest ${PGBACKREST_VERSION}, for pgop Clusters with physical backups" \
      org.opencontainers.image.source="https://github.com/ruckc/pgop" \
      org.opencontainers.image.licenses="PostgreSQL AND MIT"

# Debian security updates the base image does not have yet. The PostgreSQL
# packages stay at the base image's version (held), and gosu is removed:
# the entrypoint only uses it when started as root, which pgop never does
# (spec.podSecurity.runAsUser is at least 1), and it is built with an old Go.
RUN apt-mark hold $(dpkg-query -W -f '${db:Status-Abbrev} ${Package}\n' 'postgresql*' 'libpq*' | awk '$1 == "ii" {print $2}') >/dev/null \
 && apt-get update \
 && apt-get upgrade -y --no-install-recommends \
 && apt-get install -y --no-install-recommends \
      ca-certificates libbz2-1.0 liblz4-1 libpq5 libssh2-1t64 libssl3t64 libxml2 libzstd1 zlib1g \
 && rm -rf /var/lib/apt/lists/* \
 && rm -f /usr/local/bin/gosu \
 && install -d -o postgres -g postgres -m 0750 /etc/pgbackrest /var/log/pgbackrest /var/spool/pgbackrest /tmp/pgbackrest

COPY --from=builder /out/usr/bin/pgbackrest /usr/bin/pgbackrest
RUN pgbackrest version
