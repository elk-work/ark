# Ark — guidance for coding agents

Ark is a local-first work record system beside Git, written in Go. Read
`docs/principles.md` before making design decisions; `docs/v1-spec.md` is
the implementation contract.

## Commands

- Build: `go build ./...`
- Test: `go test ./...` (integration tests create temp Git repos; no network)
- One test: `go test ./internal/store -run TestTaskLifecycle`
- The whole suite (including sync) is self-contained: temp Git repos, temp
  SQLite files, no external services.

## Architecture in one paragraph

`cmd/ark` → `internal/cli` (cobra) → `internal/app` (finds `.ark/`, opens
SQLite, resolves the acting identity) → `internal/store` (all record
operations). Every mutating store method runs one SQLite transaction that
writes the record, a row in `mutations` (the intent, for future cloud sync),
and the FTS index update together. `internal/git` shells out to the Git CLI
with machine-readable flags — never reimplement Git. Schema lives in
`migrations/*.sql` (embedded, forward-only, numbered).

## Invariants to preserve

- A repository managed by Ark stays a completely normal Git repository.
- Every record carries `created_by` + `created_by_type` (human or agent).
- Comments, thread messages: append-only; corrections use `supersedes_id`.
- Submitted reviews are immutable; artifacts are immutable by checksum.
- Every local write logs a mutation in the same transaction — no exceptions.
- Task/PR numbers are display aliases; ULIDs are authoritative. In prose,
  write `ark:signal#14` — never a bare `#14`, which reads as (and links to) a
  GitHub issue — and always name the repository, including the one you are in.
  See README "Writing about tasks".
- Errors use `records.Error` kinds; CLI exit codes follow spec §22
  (2 validation, 3 not found, 4 conflict, 5 permission, 6 offline, 7 partial,
  8 the service's stored copy of this repository is unusable, 9 a bounded wait
  ran out).
- `--json` output is a stable interface for agents; treat field renames as
  breaking changes.
- Pure-Go SQLite driver (modernc.org/sqlite); do not introduce CGO.

## Sync architecture (Phases 4–5, RFC-0001)

`cmd/ark-server` (internal/server) is the authoritative service: one SQLite
database per repository (internal/server/repodb), persisted to GCS as
`repos/<id>.db` with the object generation as a compare-and-swap, or to a
local directory in dev/tests. Records are JSON documents with a per-repo
revision counter; `field_revisions` powers spec §10.4 field-level merges
(title/body overlap → conflict; other overlaps → cloud wins);
`applied_mutations` makes pushes idempotent, which is also what makes lost
CAS races safe to replay — Update handlers rerun their whole closure on
retry, so they must be idempotent and reset their accumulators. The client
(internal/sync + internal/cloud) pushes the mutation queue, uploads artifact
blobs via signed URLs, then pulls records after its cursor and upserts them
(internal/store/sync.go) with deferred FK checks. Server-assigned display
numbers can be rewritten on collision — the ULID is authoritative, so local
numbers are indexed but not unique. Tokens resolve ARK_TOKEN → OS keyring
(macOS Keychain, Windows Credential Manager, Secret Service, via
zalando/go-keyring — pure Go) → ~/.ark/credentials.toml, never live in the
repository, and never reach another process's argv. A keyring that fails
warns on stderr before the fallback; see spec §20.

## This repository is not itself managed by Ark

Ark bootstraps on GitHub and has no `.ark/` of its own — deliberately. See
**"How Ark's own work is tracked"** in the README for why. What it means here:

- `ark status`, `ark task`, and every other record command **fail in this
  repository** with "no `.ark` directory found". Expected; do not `ark init`.
- File Ark feature requests and bugs as **GitHub issues on `elk-work/ark`**
  (`gh issue create -R elk-work/ark`), not as Ark tasks.
- To exercise Ark for real, use a repo that carries `.ark/` — **scout, signal,
  pulse, watch, or tailor** (`ark -C pulse status`). `pulse` is the smallest.

## Landing a PR

Green CI, not a draft, no `hold` label ⇒ it lands — the fleet-wide standard is
[elk/docs/pr-flow.md](https://github.com/elk-work/elk/blob/main/docs/pr-flow.md).

## What is deliberately absent (V1)

Workspaces, projects, milestones, a custom merge
engine, full `gh` parity.

**Git hosting** (elk-work/ark#125) was on this list until 2026-10-24. The
service now serves bare repositories over smart HTTP
(`internal/server/smarthttp.go`), and principle 001 is why that is not a
rebuild of Git: `git upload-pack` and `git receive-pack` speak the whole
protocol, and Ark adds nothing to Git's model — no refs, hooks or objects of
its own. docs/self-hosting.md § Git hosting is the operator's view. Do not add primitives without a demonstrated
need (principle 005).

The read-only breakdown board is served at `/ui/` (RFC-0005). Browser
sessions may authorize only board GET routes; existing writes remain Bearer-only.

**Multi-user authorization has landed.** `docs/rfc-0003-elk-issued-credentials.md`
(accepted 2026-07-28) replaced the single bearer token with per-principal
credentials and per-repository `read`/`write`/`admin` grants, in the slices
elk-work/ark#43, #52, #53 and #54. The one shared `ARK_API_TOKEN` V1 began
with is optional, and a deployment that has cut over runs without it.

- **Landed (#43).** `auth.db` holds `principals`, `credentials` and `grants`;
  `s.auth` is dual-path (`internal/server/auth.go`), so where the legacy
  `ARK_API_TOKEN` is still configured it and an `arkc_…` credential both
  authenticate; `POST
  /v1/principals` plus `ark principal create` mint credentials from
  `ARK_BOOTSTRAP_TOKEN`, with no identity provider.
- **Landed (#52).** Grants are enforced on every route
  (`internal/server/grants.go`), and the actor binding with them
  (`grantsactors.go`): a push written as an actor bound to another principal
  is refused, while carrying that actor's record stays the no-op every sync
  depends on. `ark repo grant <email> --read|--write|--admin` issues one, and
  the first principal to register a repository administers it. Spec §19.2 is
  the contract. **The legacy service token, where one is configured, carries
  implicit `admin` everywhere and is checked against no grant** — that is
  what kept a fleet working through the migration. #54 replaced that
  break-glass (D124: every repository gets a real `admin` grant before the
  token retires) rather than only removing it.
- **Landed (#53).** The device flow: `POST /v1/device/{code,token,approve}`
  (`internal/server/device.go`, spec §20.1) and `ark login` with no arguments,
  which prints a code, polls, and stores the credential the service issues.
  `ARK_IDP_APPROVAL_URL` and `ARK_IDP_KEY` turn it on; unset, there is no
  device login and nothing else changes. Approval may seed `read` grants, and
  seeding only ever adds — it never removes one and never grants `write`.
- **Landed (#94, ruled D116 2026-08-30).** The two service-wide acts, and the
  identity entitled to them: an **operator** is a principal with
  `operator_since` set (`internal/server/operators.go`, spec §20.2, RFC-0003
  Amendment 1). `GET /v1/principals` is the roster and is operator-only;
  `POST /v1/credentials/{id}/revoke` retires one — an operator on anybody's, a
  holder on their own; `GET /v1/credentials` is how a holder finds the id to
  pass. `ark principal list`, `ark credential list|revoke`, and `ark principal
  create --operator`. The first operator is seeded by `ARK_BOOTSTRAP_TOKEN`
  into a service that has none, and after that the bootstrap token mints but
  cannot promote. **The legacy service token is not an operator** — a
  service-wide act names a person, and the string the fleet shares names
  nobody.
- **Landed (#54, Stage 3).** `ARK_LEGACY_TOKEN` is the dial the cutover turns:
  unset or `full` is today's behaviour, `readonly` lets the legacy bearer pull
  and refuses every write with `permission` (logging `principal=legacy
  mode=readonly` and the route, which is the "who has not moved yet?" list),
  and `off` stops registering the legacy branch so the token is an unknown
  credential. Any other value fails startup. `internal/server/legacy.go` owns
  every decision it makes; `grants.go` caps the implicit level and
  `handleRegisterRepo` refuses repository *creation* by hand, because
  registration asks for `read` — the re-registration every pull begins with
  must keep working.
- **Landed (#54, Stage 4).** `ARK_API_TOKEN` is optional. Unset, the legacy
  branch is not registered — `Server.legacyMode` is `off` whatever the struct
  says, and `authenticate` never compares a bearer against an empty token —
  so the old string is answered like any unknown bearer. Its two remaining
  jobs moved: `ARK_SIGNING_KEY` signs local-mode blob URLs and is required in
  local mode without the token, and `ARK_BOOTSTRAP_TOKEN` (plus an operator's
  own credential) mints principals. `ResolveLegacyMode` refuses startup on
  `ARK_LEGACY_TOKEN=full|readonly` with no token, because that combination is
  most likely a redeploy that dropped the secret.
- **Not yet.** Nothing writes `principals.disabled_at`, and an operator
  cannot be demoted — both are edits to `auth.db`.
