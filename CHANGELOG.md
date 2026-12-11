# Changelog

All notable changes to SupaCove (formerly supabackup).

## [Unreleased]

## [0.5.3] — 2026-12-12

### Fixed
- **Statement-level `restore.sh` companion globals filter (`recovery/kit.go`)**: replaced line-based `CREATE ROLE` / `ALTER ROLE` filtering in `SUPACOVE_APPLY_GLOBALS=1` with a POSIX `awk` SQL statement lexer so quoted role names containing ` WITH ` or embedded newlines cannot bypass bootstrap/admin role protection, and multiline SQL string literals (such as `COMMENT ON ROLE`) are preserved intact. Also switched non-system role exclusion from unescaped `NOT LIKE 'pg_%'` to `left(rolname, 3) <> 'pg_'` so ordinary roles like `pgadmin` are handled accurately in both preflight and `SUPACOVE_GLOBALS_FORCE=1`.
- **Dumper subprocess `HOME` isolation for `sslmode=require` (`dumper`)**: `pg_dump` and `pg_dumpall` subprocesses now isolate `HOME` to their private `0700` passfile directory whenever certificate verification is not requested (or when `SB_PG_SSLROOTCERT` overrides the CA bundle), preventing an ambient `~/.postgresql/root.crt` on bare-metal hosts from silently upgrading `sslmode=require` into `verify-ca`.
- **Restore verification of `includeSchemas: ["public"]` archives (`verifier/toc.go`)**: added `FilterPublicSchemaTOC` to omit redundant `SCHEMA - public` (`CREATE SCHEMA public;`) entries during embedded and external restore verification against fresh `template1` databases, while preserving `public` ACLs, comments, and all custom schemas.

### Documentation
- Expanded bilingual documentation walkthroughs (`zh` + `en`) with 4 new console screenshots (`backup-options`, `verify-checks`, `verify-targets`, `verify-report-drawer`) and refreshed `overview` and `backups-history` captures.

## [0.5.2] — 2026-12-11

### Fixed
- **PostgreSQL 16–19 grouped Large Object TOC parsing (`verifier/toc.go`)**: added `BLOB METADATA`, `BLOBS`, `BLOB DATA`, `BLOB COMMENT`, and additional PostgreSQL 15–19 TOC descriptors (`SECURITY LABEL`, `SHELL TYPE`, `DATABASE PROPERTIES`, `CONVERSION`, `PARAMETER ACL`) to `knownTOCDescs` so databases containing Large Objects no longer degrade `ParseTOC` to catalog-only fallback (`tocParsed: false`).
- **`libpq` vs `pgx` TLS parity with `SB_PG_SSLROOTCERT` (`pgclient`, `dumper`, `verifier/external`)**: only inject `PGSSLROOTCERT` into `pg_dump`, `pg_dumpall`, and external `pg_restore`/`psql` subprocesses when `sslmode` is `verify-ca` or `verify-full`. Previously, setting `SB_PG_SSLROOTCERT` globally caused `libpq` to silently upgrade `sslmode=require` into `verify-ca`, breaking managed providers that use private CAs (such as Supabase Session Poolers) even after `TestConnection` succeeded.
- **Offline `restore.sh` companion globals bootstrap-role safety (`recovery/kit.go`)**: when `SUPACOVE_APPLY_GLOBALS=1` runs against a fresh PostgreSQL cluster, `restore.sh` now automatically skips `CREATE ROLE <role>;` and `ALTER ROLE <role> WITH ...` for the target cluster's bootstrap/current admin role(s) (`oid = 10`, `postgres`, `current_user`) so `ON_ERROR_STOP=1` no longer fails on `role "postgres" already exists` and active session credentials are never overwritten mid-restore. When `SUPACOVE_GLOBALS_FORCE=1` is set on an existing cluster, `CREATE ROLE` lines for already-present roles are also skipped idempotently.

## [0.5.1] — 2026-12-11

### Added
- **PostgreSQL HA URIs, `channel_binding`, `target_session_attrs`, schema/table-data filters, companion globals & parallel `-Fd` dump/restore (`v0.5.1`)**:
  - Added native `channel_binding` (`prefer|require|disable`), `target_session_attrs` (`any|read-write|read-only|primary|standby|prefer-standby`), and multi-host HA URI support (up to 8 hosts including bracketed IPv6, up to 2,048 bytes) across `pgclient`, `dumper`, `verifier/external`, and frontend `connection.ts`, with per-host `netguard` SSRF pinning (`ConnectPinnedByHost`), 1:1 `DSNWithHostaddrs`, full Cartesian `CheckSameHostConflict`, and writable-session enforcement on external verify targets.
  - Added per-database backup options (`0020_pg_dump_options.sql`, `GET/PUT /api/databases/{id}/backup-options`, `BackupOptionsForm.tsx`) for `includeSchemas`, `excludeSchemas`, `excludeTableData`, `includeGlobals`, `dumpJobs` (`1..8`), and `restoreJobs` (`1..8`).
  - Enforced fail-closed pre-dump assertions on schema/table-data filters (existence checks, partitioned parent `relkind='p'` rejection, cross-schema extension dependency detection, zero-hit guard, explicit `--blobs` when schema-filtered) and added `data_excluded` status to deep restore verification.
  - Added optional companion `pg_dumpall --globals-only` encrypted export (`<uuid>.globals.sql.age`) with superuser probing (`--no-role-passwords` fallback), unified managed key namespace across S3/SFTP/WebDAV, full Upload/Resume/Reconcile/Prune lifecycle alignment, `GET /api/tasks/{id}/globals`, and hardened `SUPACOVE_APPLY_GLOBALS=1` support in `restore.sh`.
  - Added parallel `pg_dump --format=directory --jobs=N` (`dumpJobs >= 2`) using an isolated sibling `dumpwork/` (`0700`) streamed directly into a deterministic tar + `age` single ciphertext (`.dir.tar.age`), zero-trust streaming tar allowlist extraction in `verifier/archive.go`, parallel `pg_restore --jobs=M` (automatically forced to `1` for TimescaleDB), and `directory_tar` support in `restore.sh` (`SUPACOVE_WORKDIR`, `SUPACOVE_RESTORE_JOBS`).
- **Deep table, row & object-level restore verification**:
  - Added strict archive TOC parsing (`pg_restore --list`) with exact restored catalog cross-checks for non-system, non-extension tables (including partitioned parents), views, materialized views, sequences, foreign tables, indexes (failing on invalid/unready indexes), non-internal triggers, routines, extensions, and large objects.
  - Added catalog-only source per-table baselines (`reltuples` + real-time `pg_stat_all_tables.n_live_tup`, capped at 5,000 tables) and `pg_shdepend`-backed role dependency collection covering schema/routine/sequence/default-ACL grantees, plus `manifest_sha256` integrity verification before restore checks.
  - Added budgeted per-table row auditing (exact `COUNT(*)` up to `64 MiB`/table, `512 MiB` cumulative, 500 tables; oversized fallback to `pg_stat_all_tables.n_tup_ins` + O(1) `EXISTS`) and silent-empty-table failure detection (`reltuples >= 100 && n_live_tup >= 100 && restored == 0`).
  - Added optional per-database read-only SQL verification assertions (`GET/PUT /api/databases/{id}/verify-checks`, `truthy`/`non_empty`/`zero_rows`) executed in a hardened `NOSUPERUSER` sandbox (`sb_verify_owner` ownership reassignment + `sb_verify_reader` with `pg_read_all_data`, `BYPASSRLS`, explicit `BEGIN TRANSACTION READ ONLY`, `5s` per-query / `30s` phase timeout).
  - Added migration `0018_verify_deep_checks.sql`, on-demand `GET /api/tasks/{id}/verify-report` (with lightweight `verifyRows` + `hasVerifyReport` on `Task`), and console UI editors and expandable deep-verification report drawers.
- **Verifier hardening**:
  - Replaced substring-based Supabase TOC filtering with strict two-pass structured TOC filtering aligned with `recovery/kit.go`.
  - Upgraded pre-restore disk budget to incorporate `manifest.Source.PhysicalSizeBytes`, switched `verify_detail` truncation to UTF-8 rune-safe `redact.TruncateRunes`, and clarified `verify.go` terminal status handling.
- **Extension matrix, dynamic `shared_preload_libraries`, external verification targets & TimescaleDB hooks**:
  - Preinstalled 6 lightweight PGDG PostgreSQL 19 extensions (`pgvector`, `pg_partman`, `pg_cron`, `hypopg`, `pgaudit`, `pg_repack`) in the default runtime image with build-time `.control` assertions, plus validated `ARG PG_EXTRA_EXTS` and `make image-full` (`postgis-3`, `http`, `hll`, `roaringbitmap`).
  - Added strict allowlisted dynamic `shared_preload_libraries` (`pg_stat_statements`, `pgaudit`, `pg_cron` with `cron.launch_active_jobs=off` & `cron.max_running_jobs=0`, `auto_explain`) and zero-`initdb` `.control` pre-checks.
  - Added reusable external PostgreSQL 13+ verification targets (`0019_external_verify_targets.sql`, `GET/POST /api/verify-targets`, `POST /api/verify-targets/{id}/test`, `DELETE /api/verify-targets/{id}`, `GET/PUT /api/databases/{id}/verify-config`) alongside global env fallbacks (`SB_VERIFY_MODE`, `SB_VERIFY_TARGET_URI` / `SB_VERIFY_TARGET_URI_FILE`, `SB_PG_SSLROOTCERT`), explicit data-copy acknowledgement, anti-self-target conflict guards, single-decrypt `auto` routing, ephemeral database-local `NOLOGIN` read-only roles on superuser targets, `DROP DATABASE ... WITH (FORCE)` + instance-scoped orphan sweeps, and TimescaleDB `pre_restore` / `post_restore` hooks with symmetric `_timescaledb_*` internal schema exclusion.
  - Added console UI management (`VerifyTargetsPanel`), per-database verification routing selectors in `VerifyChecksForm`, and external/preload/TimescaleDB/skipped-check badges in `VerifyReportDrawer`.

## [0.4.0] — 2026-12-11

### Added
- **SFTP & WebDAV storage destinations**:
  - Added native `sftp` (`github.com/pkg/sftp` + `golang.org/x/crypto/ssh`) and zero-dependency RFC 4918 `webdav` storage backends alongside `s3`, `r2`, and `b2`.
  - SFTP supports password and SSH private key authentication (including passphrase-encrypted keys sealed in a backwards-compatible `sbv2:` AES-GCM envelope), fail-closed SSH host key pinning with one-click `POST /api/destinations/probe/sftp` (rate-limited, SSRF-guarded) and an explicit opt-in `insecureSkipHostKey` toggle with UI warnings, modern host key algorithms only, symlink containment, atomic temp-file renames, and managed-key delete allowlisting.
  - WebDAV supports URLs with base paths, recursive `MKCOL`, atomic `PUT` + `MOVE` commits, pre-delete `PROPFIND Depth: 0` non-collection guards, disabled HTTP proxy bypass, and strict same-origin non-downgrading redirect checks.
  - Added unified proxy streaming download fallback on `GET /api/tasks/{id}/download` for SFTP/WebDAV destinations when local staging has been pruned (validating remote size with `409 remote_object_mismatch`), while `GET /api/tasks/{id}/download-url` returns `409 presign_unsupported`.
  - Updated frontend Storage & Backups UI for all 5 platforms (`s3`, `r2`, `b2`, `sftp`, `webdav`) with dynamic fields, SFTP fingerprint probing, and direct proxy downloads.
- **Full PostgreSQL 19 feature support**:
  - Upgraded the container image's embedded restore verifier from PG 18 to `postgresql-19` + `postgresql-contrib-19` (with `create_main_cluster = false` and build-time binary assertions), supporting automatic restore verification of PostgreSQL 14–19 sources.
  - Added `SB_DUMP_COMPRESS` (empty/gzip default; strict allowlist `gzip[:1-9]`, `lz4[:0-12]`, `zstd[:1-22]`, `zstd:long`, `zstd:level=1-22[,long]`) and `SB_DUMP_STATISTICS` (opt-in `--statistics` on PG 18+); recorded actual compression, `includeStatistics`, `minRestoreMajor`, `minTargetMajor`, `standardConformingStrings`, and `defaultToastCompression` in backup manifests.
  - Added PG 19 `standard_conforming_strings=off` protection: prefers `pg_dump >= 19` for pre-19 `scs=off` sources and gates incompatible pre-19 dumps in both the embedded verifier and generated `restore.sh` kits.
  - Optimized embedded verification with pre-`initdb` `postgres --version` fast rejection, `--no-data-checksums` on throwaway PG 18+ clusters, non-system dependency role pre-creation, and surfaced `filteredSupabaseTOC` errors.

### Security
- Upgraded Go toolchain to `1.27.5` (`go.mod`, `Dockerfile`) and `github.com/go-chi/chi/v5` to `v5.5.0`, resolving Go standard-library advisories (`GO-2026-7037`..`7052`) and `GO-2026-6823` (`ClientIPFromXFF`).

## [0.3.0] — 2026-12-10

### Added
- **Post-quantum hybrid backup encryption (`ML-KEM-768 + X25519`)**: upgraded
  `filippo.io/age` to `v1.4.0`. `supacove age init` now defaults to FIPS 203
  hybrid keys (`age1pq1…` / `AGE-SECRET-KEY-PQ-1…`) while retaining full
  backwards compatibility with existing classic X25519 keys (`age1…`) and
  offering `--classic` for restore hosts pinned to `age < 1.3.0`.
  - Expanded OpenAPI `AgeRecipientRequest.recipient` limit to `4096` chars to
    accommodate 1,959-char Bech32 PQ recipients without breaking clients.
  - Recovery kits (`restore.sh`) now classify encryption strictly from each
    backup's own manifest (`m.Archive.Encryption.Recipient`), embedding a
    pure-POSIX `age >= 1.3.0` version gate (rejecting `< 1.3.0` and `1.3.0`
    prereleases with exit 3) for PQ archives while labeling legacy empty
    manifests honestly as `unknown`.
  - Added `SB_VERIFY_TIMEOUT` (default `5m`) so multi-GB databases can configure
    an appropriate embedded restore verification wall-clock budget.
- **PostgreSQL 19 client & toolchain upgrades**:
  - Upgraded Go toolchain to `1.27.4` (`go.mod`, `Dockerfile`), added
    `postgresql-client-19` to the container image (`14–19` client matrix; PG 19
    sources classify honestly as `unsupported` on the embedded PG 18 verifier).
  - Replaced discontinued `minio/minio` in `compose.yaml` with
    `docker.io/pgsty/silo:RELEASE.2026-11-12T00-00-00Z`.
  - Upgraded `docs-site` Next.js (`16.4.0` → `16.5.1`) and `zod` to clear all
    production audit vulnerabilities.

### Security
- **Age private key scrubbing**: `pgclient.SanitizeMessage` and the verification
  redactor now actively scrub both classic (`AGE-SECRET-KEY-1…`) and hybrid
  (`AGE-SECRET-KEY-PQ-1…`) private keys prior to truncation; `PutAgeRecipient`
  returns fixed-text validation errors so mis-pasted private keys are never
  echoed.
- **Webhook & heartbeat URL encryption at rest and API redaction**: webhook
  URLs (`webhooks.url`) and per-database heartbeat URLs
  (`databases.heartbeat_url`, preserving `""` and `"-"` sentinels) are now
  encrypted at rest with the master key (`enc:v1:` prefix) and migrated
  automatically on startup (note: once encrypted, downgrading to a pre-fix
  binary will not decrypt `enc:v1:` rows). API responses return redacted
  `scheme://host/***` display values, reject redacted placeholders on write,
  and add `POST /api/webhooks/{id}/test` for testing saved targets.
- **Unified `netguard` SSRF defense**: fail-closed IP/host validation (covering
  IPv4/IPv6 link-local, AWS/GCP/Alibaba cloud metadata, RFC 6052 NAT64
  prefixes, IPv4-compatible/translated and 6to4 addresses) applied across
  webhooks/heartbeat, S3/R2/B2 storage clients, `pgclient` (`pgx`), and
  `pg_dump` (`hostaddr` pinning) while preserving LAN MinIO and local PG.
- **Auth & HTTP hardening**: `X-Forwarded-For` is honored only when the TCP
  peer matches `SB_TRUSTED_PROXIES`; CSRF tokens upgraded to HKDF-derived
  `v2.` subkeys with seamless legacy `v1` transition; login rate limiter
  normalizes IPv4-mapped IPv6 and aggregates IPv6 by `/64` prefix while
  preferring unlocked entries during eviction; HSTS enabled under HTTPS and
  CSP tightened (`base-uri 'none'`, `object-src 'none'`, `form-action 'self'`);
  download endpoints emit `Content-Disposition: attachment` and clear write
  deadlines for slow streaming/reconcile paths.
- **Redaction hardening**: longest-first deduplicated secret matching with
  non-fail-open fallback, full URL/JSON/XML escape coverage, and UTF-8
  rune-safe truncation across errors, logs, and notifications.

### Fixed
- **Scheduling & outbox reliability**: newly created or updated cron schedules
  anchor `last_scheduled_at` to `now` instead of firing an immediate dump on
  the next tick; schedule updates run in a single transaction; `GET /api/overview`
  now populates `scheduleDue`; outbox tracks per-target `delivered_targets`
  (migration `0016`) to avoid duplicate webhook deliveries during partial
  retries and runs bounded parallel delivery.
- **Backup, storage & verification pipeline**: fixed S3 multipart sizing for
  backups >156 GiB, remote retention filtering and manifest-first deletion,
  startup remote-resume timeout/secret-redaction/retention handling, isolated
  verifier remote-fetch directory, conservative stale-PID detection, and
  recovery-kit POSIX-only conninfo validation & `SUPACOVE_ALLOW_NONEMPTY=1`
  delta table verification.
- **API, metrics & console UX**: replaced empty 500 JSON responses with
  structured errors, buffered `/metrics` exposition with `runtime/metrics`
  and collector failure omission, added top-level React ErrorBoundary and
  explicit session-check error screen, fixed masked webhook/heartbeat editing
  and popup-safe presigned downloads, and synchronized docs-site quickstart,
  sidebar numbering, and Cloudflare Pages security headers.
- **CI & Docker**: split multi-arch GHCR publish jobs to fix digest output
  overwrite, gated `:latest` to stable semver tags, fixed `.dockerignore`,
  added `go mod download` cache layer, and dropped the unused default PG 18
  cluster in the runtime image.

## [0.2.0] — 2026-10-09 · 改名发布 supabackup → SupaCove

### Changed
- **Product rename supabackup → SupaCove** across every artifact: the
  binary/CLI is `supacove` (release archives `supacove_<v>_<os>_<arch>`),
  the Go module is `github.com/web-casa/supacove`, the image is
  `ghcr.io/web-casa/supacove` (GHCR does not redirect; the FIRST
  post-rename release also mirrors the same image under the legacy
  `ghcr.io/web-casa/supabackup` tags so `:latest` followers receive the
  rename release — after that the legacy repository is frozen), metrics
  are `supacove_*` and
  webhook headers `X-Supacove-Event(-ID)` with the pre-rename names served
  as equal-valued deprecated aliases for two tagged releases, recovery-kit
  env vars are `SUPACOVE_PROFILE`/`SUPACOVE_ALLOW_NONEMPTY` (legacy names
  still honored), pg `application_name` is `supacove`, and the data files
  are `supacove.db`/`supacove.lock` — migrated automatically on the first
  start after stopping ALL legacy processes (server and CLI). `SB_*`
  environment variables keep their prefix. Docker upgrades must keep the
  original `supabackup-data` volume; systemd upgrades must keep the old
  `User`/`StateDirectory`/`SB_DATA_DIR` lines — see the upgrade notes in
  docs/deployment.md and the rollback procedure in docs/disaster-recovery.md

### Added
- GHCR container distribution: `v*` tags, after the full CI gate, publish
  `ghcr.io/web-casa/supacove` as a multi-arch image (linux/amd64 +
  linux/arm64, each built natively — no QEMU) tagged `<version>` and
  `latest`; the manifest tags go live only after the binary-release draft
  job also succeeded. Docs describe both install paths (image needs no host
  pg_dump; binaries need one)
- Standalone-binary distribution: `v*` tags, after the full CI gate,
  cross-compile linux/amd64, linux/arm64, darwin/amd64 and darwin/arm64
  tar.gz archives plus `SHA256SUMS` and attach them to a draft GitHub
  release (human review before publishing). `make release` reproduces the
  same artifacts locally. The single file embeds the SPA, the SQLite
  control plane and the scheduler; the only external runtime dependency is
  a host `pg_dump` client (install matrix in docs/deployment.md
  二进制发行版, shipped as README.md inside every archive)
- Recovery kit `supabase` profile: Supabase backups restore with a kit that
  checks the target first (superuser connection; every extension of the
  archive installable — before anything is written) and restores from an
  edited table of contents that leaves out the grant on
  `graphql_public.graphql`, still under `pg_restore --exit-on-error`.
  Drilled end to end on supabase/postgres 15.8. `SUPACOVE_PROFILE`
  overrides a kit's default (the pre-rename `SUPABACKUP_PROFILE` still works). A database registered as a platform keeps that
  platform's kit when its hostname is not recognizable (self-hosted Supabase)
- Console "Storage" view: add / test / reconcile / remove storage
  destinations and choose the destination per database (previously API only)
- API: `Database.destinationId`
- docs-site: storage destinations page, Supabase backup guide, routing smoke
  test (`npm run smoke`, run in CI)

### Changed
- **BREAKING (metrics)**: gauge families dropped the illegal `_total` suffix
  (promtool lint rejects `_total` on gauges); combined with the product
  rename above the shipped families are `supacove_jobs`,
  `supacove_verification`, `supacove_remote_commits`,
  `supacove_remote_upload_failures` (with equal-valued `supabackup_*`
  aliases during the transition). The deprecated `_total` aliases were
  removed outright rather than kept, because an alias would still fail the
  promtool gate; pre-beta there are no shipped dashboards to migrate. Label
  values are now escaped with the Prometheus-legal set only (`\\`, `\"`,
  newline) — Go's `%q` previously emitted `\t`/`\xNN`, which real scrapers
  reject outright (GLM review round 5)
- `AbortIncomplete` (leftover multipart cleanup) now lists without any
  pagination marker and repeats to a fixed point: AWS treats a same-key
  KeyMarker as strictly-greater (skipping every session of that key) and
  MinIO invalidates both markers once earlier pages are aborted — marker
  pagination was wrong on one provider or the other either way (4/4
  observed MinIO runs left one of 101 sessions behind)

### Fixed
- Deleting a destination that a database is still assigned to is refused
  (`409 in_use`); it used to succeed and fail every later backup of that
  database
- `GET /tasks/{id}/download-url` for a backup whose destination was deleted
  answers `409 destination_removed` instead of an empty 500
- `POST /destinations`: an omitted `verifyReadback` is stored as `true`, as
  the contract says (was `false`); the response carries real
  `createdAt`/`updatedAt` (was 0)
- Destination diagnostic test: a canary that cannot be deleted now fails the
  test (the cleanup error was dropped), so write-only credentials are no
  longer accepted

- Quality gates (adopted lightweight-toolchain plan): golangci-lint v2 curated
  config (lint-clean tree), stylelint, Vitest+RTL component layer, Playwright
  e2e against the embedded binary (scripts/e2e-run.sh), oasdiff breaking gate
  vs api/openapi-baseline.yaml, in-repo /metrics exposition-format gate plus
  `make metrics-check` for promtool, CI: actionlint, Trivy image scan, pinned
  tool versions, permissions: read, concurrency groups, image needs security,
  race under CGO=1 plus a CGO=0 production-conditions pass
- Fault-matrix tests: occupied-final-path commit, lost-artifact
  reconciliation, multipart-interrupted and lost-response uploads,
  concurrent enqueue admission, retention anchor across a new failure
- Standalone restore E2E: ciphertext + offline age identity + kit script
  restore without any application state; single-byte tamper rejected
- SB_JOB_TIMEOUT (6h default) and SB_FAILED_ARTIFACT_TTL_HOURS (72h default):
  wall-clock budget per backup job — a hung stage becomes a classified
  failure instead of silently stalling the single worker (overall review
  P1-K2) — and the reclamation grace window for dead artifacts
- Graceful shutdown (docker stop / upgrade) no longer lands a running backup
  as a false `failed` (with a false failure webhook and /fail heartbeat):
  shutdown-interrupted jobs are recorded as `interrupted` and their committed
  artifacts are re-uploaded by startup convergence (overall review P1-R1)
- Failed/canceled/interrupted jobs' staging artifacts are now reclaimed after
  a grace window (`SB_FAILED_ARTIFACT_TTL_HOURS`, default 72h) — previously
  they accumulated forever and could lock all backups once the staging quota
  was hit (overall review P1-K1)
- `totalDumpBytes` now measures the compressed pg_dump archive (counted
  before age encryption) instead of duplicating the ciphertext total
  (overall review P1-A1)
- Export success-rate denominator now counts jobs that began executing;
  queued cancels are excluded from both sides (contract documents the
  denominator) (overall review P1-A2)
- Migration 0008's Down section no longer breaks rollbacks below v8
- Startup recovery annotations are idempotent: repeated restarts no longer
  grow `error_message`
- `/metrics` requires a session; SSRF dial guard now also refuses the AWS
  IPv6 metadata endpoint and NAT64-encoded link-local addresses
- UI localization (en / zh-CN) across the console and API responses
  (Accept-Language), including remediation guidance

## [0.1.0-alpha] — Phase 1–8

### Backup kernel
- PostgreSQL logical backup via `pg_dump --format=custom` with streaming age encryption
- Immutable backup UUID per job (SQLite rebuild cannot overwrite existing backups)
- Task state machine: pending → running → succeeded / failed / canceled / interrupted
- Seven error classes with retryable flag
- Staging area with quota enforcement, orphan cleanup, and durable writes

### Object storage (BYOS)
- S3-compatible destinations: AWS S3, Cloudflare R2, Backblaze B2
- Protocol C: intent → ciphertext PUT → read-back SHA-256 verification → manifest publish → remote commit
- Multipart upload with automatic abort on failure
- Protocol D: retention with anchor protection (newest committed backup untouchable)
- Bucket reconciliation (orphaned / missing / uncommitted classification)
- Presigned GET URLs for remote backup download (15 min expiry)

### Scheduling
- Per-database cron expressions with IANA timezone
- Freshness tracking by export snapshot time
- Webhook notifications for failure/expired events
- Atomic cursor advance + enqueue in a single transaction

### Security
- Single-admin bootstrap via one-time CLI token (no public takeover)
- Argon2id password hashing
- Server-side sessions with HMAC-bound CSRF tokens, `__Host-` prefix in production
- Login rate limiting with per-IP fixed window
- AES-256-GCM for credentials at rest (unique nonce, explicit auth failure)
- age encryption for backup files (identity shown once, stored offline)
- Credentials never in argv, PGPASSFILE with 0600 perms, env PG* stripped
- Escape-aware secret redaction across all error paths

### Verification (Phase 5–8 hardening)
- Embedded restore verification: throwaway PG instance (initdb → pg_restore → expected-table check → confirmed stop), no Docker socket
- Same-UID deployment constraint (NOT a sandbox — ADR-004); enablement requires explicit config + age identity
- Ciphertext hash gate → age decrypt into a restricted 0600 temp file before restore
- Extension availability (`unsupported`) and expected-table-count classification; honest result wording (no overclaimed object-set proof)
- Bucket-only chain: pruned local artifacts are fetched from the committed remote object before verification
- Single verification worker, bounded queue bound to the Runner lifecycle; interrupted runs re-queue at startup
- Every exit path after a start attempt stops the throwaway instance; an unconfirmable stop preserves the workdir as evidence
- Unix-socket path overflow fallback for deeply nested data directories

### Recovery kits (Phase 5)
- Generated `restore.sh` per backup: ciphertext SHA-256 gate, empty-target refusal, signal-safe 0700 temp workspace, table-count cross-check
- Passwords only via `PGPASSWORD`; inline/percent-encoded/spaced keyword conninfo forms refused
- Kit persisted, downloadable (`GET /api/tasks/{id}/recovery-kit`), regenerated at startup
- Honest platform guidance: Supabase notes state the FULL-database scope (auth/storage schemas included; file blobs and platform services not)

### Notifications (Phase 7)
- Transactional notification outbox: state change + notification in one SQLite transaction; bounded exponential backoff (30s→1h, 5 attempts → dead), event-id dedup, crash convergence, 15-minute delivery leases
- Webhook CRUD + synchronous test delivery; deliveries carry `X-Supabackup-Event` / `X-Supabackup-Event-ID`; link-local (metadata) destinations refused at dial time
- Dead-man switch bound to real freshness: per-database url/period/grace; success ping gated on remote commit AND snapshot age; failures ping `/fail`; `-` disables per database
- Legacy Phase-4 subscription vocabulary converted by a per-token, re-entrant migration; Down restores old words so a rolled-back binary keeps matching

### Observability & UX (Phase 7–8)
- Protected `/metrics`: jobs by status, remote-commit totals, verification distribution, last success per database, staging bytes, outbox health, protection-state counts, `supabackup_scrape_errors`
- Dashboard: protection overview (fresh/expired/never + verification badges), backup-now, kit/artifact/presigned downloads, schedule+heartbeat forms, webhook management with test, delivery log
- Task API carries the seven error classes with operator remediation text
- Volume metrics: source DB physical size (`pg_database_size`) alongside dump-archive and ciphertext sizes

### Audits
- govulncheck: 0 vulnerabilities (Go 1.26.6+, stdlib advisories cleared)
- gitleaks: no leaks in the tree
- Secret canary regression test across the four exits (task errors, webhook payloads, artifacts, logs) — caught and fixed a password-value redaction gap

### Observability
- Prometheus `/metrics` (jobs by status, last success age, databases, destinations)
- Structured JSON logging
- Dead-man's switch heartbeat after successful backup
- Health endpoints (`/api/healthz` liveness, `/api/ready` readiness)

### Known limitations
- Toolchain updated to Go 1.26.6: govulncheck reports 0 known stdlib vulnerabilities affecting this build (CI gate: security job).
- Restore verification does not check row-level data content (structure + count only)
- Single admin user (no team/RBAC)
- No PITR / WAL archiving (logical backup only)
- Destination version IDs not fully used for B2 versioned buckets
