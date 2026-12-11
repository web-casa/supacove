# supacove — single-container production image.
# Multi-stage: build SPA → build Go binary with the SPA embedded → slim runtime.
# Build (release = the `runtime` stage, the file's LAST and therefore default
# stage — a plain `docker build` cannot pick up anything else):
#   docker build -t supacove .                    # defaults to runtime
#   docker build --target runtime -t supacove .   # explicit, for scripts
# The release `runtime` stage bundles PostgreSQL 14–19 clients and the PG 19
# server + contrib binaries for optional embedded restore verification
# (disabled unless SB_VERIFY_ENABLED=1). `Dockerfile.spike` is kept only for
# the ADR-004 spike.

ARG GO_VERSION=1.27.5
ARG PG_VERIFY_MAJOR=19

FROM node:22-bookworm-slim AS frontend
WORKDIR /src
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci --no-fund --no-audit
COPY frontend/ ./
RUN npm run build

FROM golang:${GO_VERSION}-bookworm AS backend
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY backend/ ./backend/
COPY api/ ./api/
# The Go build embeds the SPA; provide it at the embed location.
COPY --from=frontend /src/dist ./backend/internal/web/dist
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}" \
    -o /out/supacove ./backend/cmd/supacove


FROM debian:bookworm-slim AS runtime
ARG PG_VERIFY_MAJOR=19
# Optional extra PGDG extension packages (e.g. "postgresql-19-postgis-3 postgresql-19-http postgresql-19-hll postgresql-19-roaringbitmap")
# for full GIS/analytics embedded verification (`make image-full`). Validated
# against a strict package-name allowlist regex before apt-get install.
ARG PG_EXTRA_EXTS=""
# PostgreSQL clients from PGDG (bookworm's own repo tops out below 19), plus
# the PG 19 SERVER + contrib + lightweight high-demand extensions for the
# embedded restore verifier (ADR-004).
# Multi-version client matrix per dev-plan §0: the kernel picks the client
# matching the SERVER major (same major preferred; never older than the server).
# The verifier stays DISABLED unless the administrator sets SB_VERIFY_ENABLED=1
# and supplies the age identity (phase-5 review P1-04).
RUN set -eux; \
    for pkg in ${PG_EXTRA_EXTS}; do \
      case "${pkg}" in \
        postgresql-${PG_VERIFY_MAJOR}-[a-z0-9]*) \
          printf '%s' "${pkg}" | grep -Eq "^postgresql-${PG_VERIFY_MAJOR}-[a-z0-9][a-z0-9._-]*\$" || { echo "invalid PG_EXTRA_EXTS token: ${pkg}" >&2; exit 1; } ;; \
        *) echo "invalid PG_EXTRA_EXTS token (must match postgresql-${PG_VERIFY_MAJOR}-*): ${pkg}" >&2; exit 1 ;; \
      esac; \
    done; \
    apt-get update \
    && apt-get upgrade -y --no-install-recommends \
    && apt-get install -y --no-install-recommends curl ca-certificates gnupg \
    && install -d /usr/share/postgres-common/pgdg \
    && curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc \
        -o /usr/share/postgres-common/pgdg/apt.postgresql.org.asc \
    && echo "deb [signed-by=/usr/share/postgres-common/pgdg/apt.postgresql.org.asc] https://apt.postgresql.org/pub/repos/apt bookworm-pgdg main" \
        > /etc/apt/sources.list.d/pgdg.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends postgresql-common \
    && printf 'create_main_cluster = false\n' >> /etc/postgresql-common/createcluster.conf \
    && apt-get install -y --no-install-recommends \
       ca-certificates tzdata \
       postgresql-client-14 postgresql-client-15 postgresql-client-16 \
       postgresql-client-17 postgresql-client-18 postgresql-client-19 \
       "postgresql-${PG_VERIFY_MAJOR}" "postgresql-contrib-${PG_VERIFY_MAJOR}" \
       "postgresql-${PG_VERIFY_MAJOR}-pgvector" \
       "postgresql-${PG_VERIFY_MAJOR}-partman" \
       "postgresql-${PG_VERIFY_MAJOR}-cron" \
       "postgresql-${PG_VERIFY_MAJOR}-hypopg" \
       "postgresql-${PG_VERIFY_MAJOR}-pgaudit" \
       "postgresql-${PG_VERIFY_MAJOR}-repack" \
       ${PG_EXTRA_EXTS} \
    && for b in initdb pg_ctl postgres pg_restore psql pg_dump; do \
         test -x "/usr/lib/postgresql/${PG_VERIFY_MAJOR}/bin/${b}" || exit 1; \
       done \
    && for ext in vector.control pg_partman.control pg_cron.control hypopg.control pgaudit.control pg_repack.control; do \
         test -f "/usr/share/postgresql/${PG_VERIFY_MAJOR}/extension/${ext}" || { echo "missing extension control: ${ext}" >&2; exit 1; }; \
       done \
    && pg_lsclusters -h >/dev/null && test -z "$(pg_lsclusters -h)" \
    && "/usr/lib/postgresql/${PG_VERIFY_MAJOR}/bin/postgres" --version \
    && "/usr/lib/postgresql/${PG_VERIFY_MAJOR}/bin/pg_dump" --version \
    && apt-get purge -y curl gnupg \
    && apt-get autoremove -y \
    && rm -rf /var/lib/apt/lists/*

# Non-root runtime user; the data volume must be writable by UID 10001.
# Pre-create the volume mountpoint with the right owner: Docker creates
# anonymous volumes as root:root, which the runtime user could not write.
RUN useradd --uid 10001 --user-group --no-create-home supacove \
    && install -d -o 10001 -g 10001 -m 0700 /app/data
WORKDIR /app
COPY --from=backend /out/supacove /app/supacove

ENV SB_DATA_DIR=/app/data \
    SB_ADDR=:8080
VOLUME ["/app/data"]
EXPOSE 8080
USER 10001:10001

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
    CMD ["/app/supacove", "healthcheck"]

ENTRYPOINT ["/app/supacove"]
CMD ["serve"]

