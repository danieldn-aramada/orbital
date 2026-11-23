# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**Orbital** is an API-first, graph-native configuration management system for modular data centers. Written in Go.

### Key Concepts

- **`orbital`** — Server running in cloud. Central configuration hub — holds design intent (configuration items) for all modular data centers, serves the Topology API for digital twin building, and exposes a config export API for orbs to consume.
- **`orb`** — Self-owned edge service running inside a modular data center. Stores and serves orbital's intended state offline. Exposes an API for other edge components (e.g., cb-agent) to submit divergence reports, which orb publishes to external storage (S3/OCI) for orbital to consume. Suitable for air-gapped deployments.

### Goals

- Air-gap ready design — operates in disconnected and edge environments without external dependencies
- Graph-first infrastructure model — represent data centers as relationships between physical and logical resources
- Topology API (digital twin) — build and query a live, traversable graph of infrastructure design intent; consumers define their own query shape
- Intent-only CMDB — mutations update authoritative design intent only; orbital is never in the reconciliation path

### Non-Goals

- Full DCIM system with dashboards, alerting, and observability
- End-to-end infrastructure control plane or management suite
- Reconciling configuration drift — orbital surfaces divergence to administrators but never auto-resolves it and is never in the reconciliation path
- Packaging, signing, or transporting config payloads — orbital's contract ends at the export API (`json.gz` + `schema.gz`); how that is packaged into a ConfigBundle, signed, and delivered to the edge is the deployment layer's concern (implemented in a separate repository)

### Design posture: compose, don't replace

**Orbital is adopted by teams at companies that already run their own DCIM, auth, ITSM and change-management tools.** Assume the adopter arrives with a stack, and design orbital to slot into it — never to replace it, and never to assume it is absent. Every Non-Goal above is an instance of this, and so are the "out of v1 scope" and "do not prescribe" entries in Settled Decisions: they are not separate judgement calls, they are one principle applied repeatedly.

What it means in practice:

- **Identity is theirs.** Auth is OIDC against the adopter's IdP; orbital's user table holds a role, not an identity system.
- **Upstream owners keep their data.** Network config, PLM and ITSM are owned elsewhere; orbital references them, and integrations go behind a Go interface rather than a schema commitment.
- **A capability that duplicates one the adopter already has must be switchable off.** Change control is the worked example — a team on ServiceNow would otherwise get two answers to "was this change approved", with orbital's flow invisible to their org's audit. That harm is what earns a toggle; see `docs/reference/CONFIG.md` for the bar and the rules.
- **Contracts end at the boundary.** Orbital publishes intent and accepts reports. Transport, packaging, signing and reconciliation are someone else's, deliberately.

**The boundary — do NOT over-apply this.** Orbital *owns* the graph, the design intent, the export contract and its own API and UI. "Compose, don't replace" governs what orbital reaches for **outward**; it is not an argument for orbital doing less at its core. If it is being used to argue against orbital owning something central, it is being misused.

## Stack

- **Go** — both `orbital` and `orb`
- **DGraph** — graph DB; stores all configuration items. Self-hosted in the same K8s namespace as orbital. Do not replace — see Settled Decisions.
- **PostgreSQL** — all operational data for `orbital` (orb registry, users, audit logs, jobs, schema versions, backup records). PostgreSQL backup handled by Azure managed PostgreSQL.
- **Valkey** — in-memory cache for `orbital`. Do not switch to Redis — see Settled Decisions.

## Architecture Notes

### Project boundary

Orbital's contract ends at the export API and report intake API. How payloads are transported, packaged, or applied at the edge is the deployment layer's concern — not orbital's.

### Deployment model invariants

The following invariants apply to Kubernetes-based deployments of orbital. Orbital's design must not violate them:

1. **Nothing in the cloud executes directly against a modular data center.** Orbital publishes intent. Edge components pull and apply configuration locally.
2. **Desired state and observed state are represented explicitly and may diverge.** Divergence during disconnection windows is data, not an error condition.
3. **Authoritative reconcilers run locally within the modular data center.** The cloud is never part of the reconciliation path. The CMDB is not part of the reconciliation path.
4. **The CMDB (DGraph) is a graph index and relationship store.** Configuration actuation flows through the deployment layer — not through the CMDB.
5. **GraphQL mutations on orbital update authoritative intent only.** They do not execute actions remotely or trigger actuation.

### Data flow

Orbital provides APIs — consumers wire the transport. Four APIs: Export (`POST /api/v1/export`), Publish (`POST /api/v1/export/jobs/:jobId/publish`), Report intake, Topology (DGraph GraphQL proxy). Orbital never initiates contact with the edge.

See `docs/reference/DGRAPH.md` for schema, Namespace/DataCenter conventions, and blue-green export topology.

### Other subsystems

Two runtime constraints worth knowing in every session:
- **Clients never query DGraph directly** — all GraphQL goes through the Go server (auth, rate limiting, caching).
- **Valkey is an optimization, not a dependency** — orbital must operate correctly without it.

Auth, audit, export/OCI/backup/restore, and orb details are in the Reference Index below.

### Orb

`orb` is a single binary (`cmd/orb/`). `orb start` is the long-running edge service — passive cache + local UI. Orb does not scan hardware, does not execute against K8s, is not a K8s controller. `orb scan` is post-MVP.

All architecture and settled decisions for orb (import pipeline, consumer dispatch, DGraphBackend, divergence intake, orb scan) are in `docs/reference/ORB.md`.

## Model & Workflow Guide

**Default model: Sonnet.** Use Opus only at specific decision points. Opus sessions should be short (15–30 min) and design-focused — then hand back to Sonnet to implement.

| Sonnet | Opus |
|---|---|
| Implementation, UI, bug fixes, seeding, scripts | Design decisions, security/authz, spike planning, cross-cutting review |
| Anything with a settled decision in CLAUDE.md | Tasks touching 3+ domains simultaneously |
| Known-spec features | New spikes being planned for the first time |

### When to suggest switching to Opus (`/effort max`)

Proactively suggest before proceeding if: (1) design work with no settled decision, (2) task touches 3+ domains, (3) security-sensitive design (authz, signing, JWT), (4) planning a new spike for the first time, (5) user says `discuss:` or `thoughts:` with significant design implications.

**Signal:** *"This is a design decision with long-term consequences — consider switching to Opus (`/effort max`) before I implement anything."*

### When Opus should signal Sonnet-ready (`/effort normal`)

When a clear plan exists and work is execution: UI changes, bug fixes, seeding, scripts, known-spec features.

**Signal:** *"Design is settled — switch to Sonnet (`/effort normal`) to implement."*

### Spike lifecycle checkpoints

1. **Before starting a new spike** → `/plan` or Opus design session; read ROADMAP.md spike definition
2. **After implementing a complex spike** → consider Opus review against deployment model invariants before marking done
3. **Before wrapping up** → check if any decisions belong in the relevant domain file (see Reference Index below)

### Session hygiene

Start a new session after each natural milestone (feature done, spike complete, bug fixed). Don't try to span a full spike in one session — compaction loses precision.

## Reference Index

### Domain files

Read the relevant doc(s) BEFORE writing code in that area — they encode conventions and silent footguns that the code alone doesn't surface. Each contains settled decisions, gotchas, and reference patterns. **When you settle a new decision, document it in the domain file — not in CLAUDE.md.**

**Most common tasks at the top:**

| Working on | File |
|---|---|
| **Adding a new ConfigItem type (schema → audit → UI)** — the canonical recipe | `docs/playbooks/add-configitem.md` |
| **Configuring what a ConfigItem page shows and edits** (`config/views.yaml`: members, editable, slug, menuWeight, order, labels, filters, columns) | `docs/reference/UI.md` § Settled Decisions · format: `config/views.yaml` header + `internal/configitems/viewconfig.go` |
| Editing GraphQL schema, **schema annotations** (three: `jsonString`, `orbIdSuffix:`, `orbIdPattern:` — `knownAnnotations` in `internal/configitems/derive.go` is the authority), queries, DQL, export, seeding, blue-green | `docs/reference/DGRAPH.md` |
| **Querying NetBox / building or reconciling a network-topology seed** (endpoints, field shapes, join keys, gotchas) | `docs/reference/NETBOX.md` |
| UI templates, HTMX, JavaScript, CSS, edit modals, JSON editor pattern | `docs/reference/UI.md` |
| Audit events, mutation recording, diff rendering, `graphql.go` proxy | `docs/reference/AUDIT.md` |
| **What orbital's audit trail guarantees, and which AU controls it satisfies** (consumer/auditor-facing; `AUDIT.md` is the internal design) | `docs/audit-model.md` |
| **Env vars / config / adding a feature toggle** (incl. the ops-vs-maturity rule) | `docs/reference/CONFIG.md` |
| **Migrations** — adding a PostgreSQL migration, `orbital migrate`, the migrate Job, applying the DGraph schema on deploy | `docs/reference/MIGRATIONS.md` |
| **REST query params and list conventions** — camelCase, `<field>_gte`/`_lte` time filters, refuse-don't-ignore | `docs/reference/REST-API.md` |
| Error responses — envelope (`error`/`code`/`httpStatus`/`hint`), `code` registry, HTTP-status mapping | `docs/reference/ERROR-RESPONSES.md` |
| Auth, sessions, OIDC, bearer tokens, role enforcement, orbctl credentials | `docs/reference/AUTH.md` |
| OCI publish, signing, export jobs, backup, restore, bundler integration | `docs/reference/OCI.md` |
| Orb-edge: import pipeline, consumer dispatch, DGraphBackend, orb UI, orb scan | `docs/reference/ORB.md` |
| **Change requests, approval policies, the write gate, propose-from-editor** | `docs/reference/CHANGE-CONTROL.md` (landscape evidence: `change-control-research.md`) |
| Divergence resolution semantics (accept/reject/ignore), MVCC, orbital→bundler contract | `docs/reference/DIVERGENCE.md` |
| Producer-facing divergence intake API (orb-side) | `docs/reference/DIVERGENCE-INTAKE.md` |
| OTel spans/logs, instrumentation, `internal/observability/` | `docs/reference/OBSERVABILITY.md` |
| Planning or starting any spike | `docs/planning/backlog.md` (definitions) → `docs/proposals/` (designs in flight) |
| Milestones / status / timeline — the one-pager | `ROADMAP.md` |
| Known technical debt | `docs/planning/debt.md` |
| Historical context: SDD, architectural proposal, SSA notes | `docs/reference/SDD-CONTEXT.md` (lookup-only; grep for keywords) |
| **Copy-paste API calls against AKS dev** (GraphQL + REST, bearer auth) | `docs/api-cheatsheet.md` · change-control endpoints: `docs/api-cheatsheet-change-control.md` |
| "Who owns configuration, and where does a change go?" — the mental model | `docs/architecture-cheatsheet.md` |
| Authenticating **to** orbital as an external service or developer (consumer-facing; `AUTH.md` is the internal design) | `docs/auth.md` |
| Cluster monitoring stack — Prometheus/Grafana/collector findings | `docs/reference/MONITORING-STACK.md` |
| Network topology design record (NIC / interface / NetworkDevice) | `docs/network-model.md` |
| Step-by-step local runbooks (divergence e2e; AAD app-role assignment) | `docs/runbooks/` |
| Pre-work history and how the project got here | `docs/project-background.md` |

**If unsure which doc fits**, grep `docs/` for a noun in your task — every doc starts with `Read this before: ...` so the first 5 lines tell you whether you're in the right place. Settled decisions live under `## Settled Decisions` in each doc.

### Cross-project references

| When working on | Read |
|---|---|
| OCI bundler pipeline, ConfigBundle integration | `docs/configbundle-integration.md` • Repo: [github.com/danieldn-aramada/configbundle](https://github.com/danieldn-aramada/configbundle) — check the repo's CURRENT `CLAUDE.md` and `ROADMAP.md` before making claims about the cross-project contract; orbital's docs about configbundle lag when configbundle ships breaking changes (see [[project_configbundle_contract_post_adr011]]) |

**Note on decision rationale:** design decisions and their rationale are inlined into the relevant `docs/reference/<DOMAIN>.md`'s "Settled Decisions" section (dated where non-obvious). The old `docs/decisions/` ADR directory was removed 2026-07-07 — the cross-referencing between reference docs and ADRs created a discoverability gap ("I'm reading AUTH.md, don't know to check decisions/010"). Historical ADRs are recoverable from `git log docs/decisions/` if deep rationale is ever needed.

## Local Development

### Dev invariant

Every developer on this project must be able to run the following without any extra setup:

```bash
make up           # terminal 1 — start all dependencies
make run-orbital  # terminal 2 — orbital on :8001
make run-orb      # terminal 3 — orb on :8010
```

Then open both UIs side by side:
- Orbital: http://localhost:8001
- Orb: http://localhost:8010

**Nothing we commit should break this flow.** Before merging any change that touches templates, handlers, routes, or the template loader, verify both UIs load without 500 errors.

Starts DGraph (blue `:8080`/`:9080` + scratch `:8081`/`:9081`), PostgreSQL (`:5432`), Valkey, MinIO, OCI registry, and orb's DGraph (`:8082`/`:9082`). **The test cluster (`:8083`/`:9083`) is NOT started by `make up`** — it sits behind the compose `test` profile and `make test-integration` starts it, applies the schema, and waits for health. It idled at ~1.4GB serving nothing. **Blue is YOURS — the integration suite runs against `:8083` and cannot touch it.** No env sourcing required — all local dev defaults are in `config.go` / `orbconfig/config.go`. See `deploy/local/docker-compose.yml` for full port map.

### Seeding

```bash
make seed   # seed DGraph with example data (run after make run-orbital is up)
```

### Running tests

```bash
make test-unit         # no services required
make test-integration  # requires: make up
make test-e2e          # Playwright UI for orbital + orb (requires both running)
make release-check     # pre-release: build images, start containers, full publish→import→restore flow (~22min)
```

## Repository Structure

`cmd/` — entry points (`orbital/`, `orb/`). `internal/` — all application logic (`handler/`, `auth/`, `graph/`, `server/`, `config/`). `web/templates/` — Go templates split by app (`orbital/`, `orb/`, `shared/`). `web/shared/static/` — JS modules, CSS, vendor libs. `schema/` — DGraph GraphQL schema. `ent/` — PostgreSQL schema + generated client. `deploy/local/` — docker-compose dev stack. `docs/reference/` — domain reference files (Settled Decisions live here, inline). `e2e/` — Playwright tests.

## Working Style

- Don't add comments that just restate what the code does. A doc comment is 1–2 sentences saying what something is (Go convention), plus a *why* only where the code can't say it (a constraint or a trap). History and rationale go in the commit or `docs/reference/`, never in code. Don't copy the essay-length comments in older files.
- Don't refactor code that wasn't part of the request — ask first
- Don't add third-party packages without asking first
- Only touch files relevant to the task
- Don't clean up unrelated code while working on something else
- Don't add TODOs or placeholder comments
- All styles go in `web/sass/main.scss` — never edit `web/shared/static/css/main.css` directly. See `docs/reference/UI.md` for JS/HTMX/template patterns.
- **HTML fragment negotiation uses `HX-Request: true`, never a separate URL** — when a handler needs to return an HTML fragment for the UI and JSON for API callers, branch on `c.Request().Header.Get("HX-Request") == "true"` inside the **existing** handler. Do not create a sibling `/rows` or `/fragment` route. Violates REST content negotiation (RFC 7231) and breaks the `/api/v1/` contract.
- **Multi-step work starts with an acceptance list, and I wait for your OK before implementing.** Any task that is 3+ steps, a new feature, a spike, or touches a security/data guarantee: post a NUMBERED acceptance list first — one line per observable behaviour that must hold when the work is done — then stop until you approve it. A wrong or missing item is cheapest to fix before any code exists. Skip the ceremony for typos, copy changes, and one-line fixes.
  - **Tests are transcribed FROM that list, one item to one test name, before any test body is written.** Never author tests by describing what the code already does — a test written from an implementation can only confirm that implementation, so it inherits the gap instead of catching it.
  - **Before reporting done, walk the list and name the test covering each item.** "The suite is green" is a different claim from "the list is satisfied", and they diverge silently when the list and the tests were written independently.
  - **A code comment asserting a property is not evidence of it.** Spike 36 shipped a bypass whose comment read "allowed and recorded as such" directly above a `logger.Warn` — every re-read confirmed the claim instead of checking it. If a comment states a guarantee, something must assert it.
  - *Why:* the Spike 36 session-2 plan required "audit event flagged privileged" in three separate places. The test was written afterwards from the code, asserted only "no error" and "the value changed", and the audit half vanished without a trace. Suite green, gate reported satisfied, guarantee absent.
  - **This does NOT mean every item becomes a permanent test** — it composes with the calibration rule below. The list says what must be true; the calibration rule decides how each item is *verified*. An item may be discharged by a live check against the local stack or a visual confirmation, and the walk-the-list step then names that instead of a test. What is never acceptable is an item with nothing behind it at all.
- **Write tests only when they guard a specific regression class — not by default.** Before writing a test, name the regression in one sentence: "this catches X if someone changes Y." If the assertion is just "the function returns what I just made it return," it's tautological theater — skip it. Default to NO test unless ONE of these holds: (a) you can name a concrete future change that would silently break behavior and this test would catch it; (b) the failure mode isn't obvious from the visual check the user already performs (HTML escaping, error-path branching, edge cases); (c) the function is pure with edge cases (nil, empty, missing fields) where the edge cases ARE the regression class; (d) one of the specific rules below (persistence round-trip, etc.) mandates it. The cost of a test is paid forever — review time, maintenance churn when the code shifts, false confidence when a passing test asserts the wrong thing. The benefit is one specific regression avoided. Most behavioral changes don't earn a test under this calibration; that's the right answer.
- **Run tests after writing them** — always run the relevant test command after writing new tests. If tests fail, diagnose and fix before reporting done. Do not hand back failing tests.
- **Test at the lowest isolatable level** — don't write an e2e test when a unit test can cover the same behavior. Level order: unit (no services) → integration (real services) → e2e (browser). Choose the lowest level where the behavior is fully exercised.
- **Any persistence requires a round-trip test — and audit/observability writes ARE persistence.** If data is written to disk, PostgreSQL, or any file: write a test that writes, **reads back through the path a consumer would actually use**, and asserts. Persistence bugs are invisible without this. E.g., a new `bool` field on a struct written to JSON must be verified to survive encode+decode. This is a concrete regression class (silent serialization loss) — it earns the test by default.
  - **The rule covers anything written for someone to read LATER**: audit-event fields, provenance stamps, retention markers, job records. These look like logging, so the rule gets skipped — that misclassification is the bug. Spike 36 shipped a `bypass_roles` privileged write whose only record was a `logger.Warn`; the plan required it on the audit event in three places, the code asserted "recorded as such" in a comment, and nothing read it back. It was invisible until someone asked.
  - **Read back through the consumer API, not the write path.** Grepping the process log proves the log line, not the audit row. If the guarantee is "an operator can find this in `GET /api/v1/audit-log`", the test queries `GET /api/v1/audit-log`.
  - **Assert the negative too.** A flag that fires when nothing happened is worse than no flag — it trains whoever reads the record to ignore the field. Test both that it appears when it should and that it is absent when it should not.
  - **Why these specifically:** every other kind of bug announces itself — a refusal 403s, a merge deadlocks, a page 500s. A missing audit row changes nothing observable at the time, and is only discovered when someone asks a question that can no longer be answered.
- **Don't write integration tests you can't run locally.** When the surrounding package has an unrelated build break (e.g. a separate `_integration_test.go` references a stale signature), an integration test you can't execute is zero-signal noise. Skip it, note the gap in the PR description, and revisit when the build is restored. Do not write tests "for symmetry" with code you can't validate.
- **Don't duplicate visual validation.** If the user verifies the change by clicking once in the browser, a unit test asserting the same DOM shape is overhead. Reserve tests for what the user can't see by clicking: HTML escape, error branching, edge cases, contract shape, security-sensitive paths.
- Before marking a task as done: check whether any decisions made this session should be documented. Domain-specific decisions go in the relevant `docs/reference/` file (see Reference Index above). Only cross-cutting platform decisions go in CLAUDE.md's Settled Decisions.

### Conversation conventions

- Messages starting with **"thoughts:"** or **"discuss:"** — do not write any code or files, respond conversationally only.
- Messages starting with **"propose:"** — produce a written design proposal for review, do not write any code.
- Messages starting with **"challenge:"** — no code. User will lead with a thesis ("I believe X because Y"). Respond by: (1) verifying you understood the design correctly, (2) comparing it to standard/best practices from your knowledge base, (3) surfacing gaps or risks in the reasoning. Be adversarial — the goal is to stress-test the design, not validate it. Read relevant design docs before responding.
- Messages starting with **"validate:"** — no code. Check the user's reasoning against the design docs and your knowledge base. Confirm what holds, flag what doesn't. Less adversarial than `challenge:` — the user believes this is correct and wants exceptions surfaced.
- Use `/plan` mode for architecture and schema design discussions before any implementation begins.
- Run `/wrap-up` at the end of a session to update CLAUDE.md, save memories, and update Current State.

## Settled Decisions

These are cross-cutting platform decisions. Domain-specific decisions live in the domain files listed above — **that is where new decisions belong when you document them.**

- **API-first means orbital's own UI is a thin renderer.** Anything the orbital UI displays, an upstream client (AEP, orbctl, a third party) must be able to display with the same ease — so response shapes carry what the view needs, and the UI does not compute it. **Bespoke client-side logic in orbital's UI is a signal the API isn't carrying its weight** — fix the response, don't add a walker to the JS. Real burn: the export-preview response was a nested tree, so `orbital.js` had to flatten it; that same walk would have been re-implemented by every integrator. Flattened 2026-08-24. Corollary: orbital's UI is a **first-class consumer of orbital's public API**, never a privileged server-rendered path.
- **`CHANGELOG.md` at repo root is the source of truth for release notes — NOT the GitHub release page.** [Keep a Changelog](https://keepachangelog.com) format, `## [Unreleased]` appended as work lands. **The deciding reason is air-gap:** orbital ships to disconnected environments, and an operator holding the tarball with no network must still be able to read what changed — release notes that live only on a website contradict the product's own premise. Two supporting reasons: the repo is migrating orgs and Release objects do not always survive that, and orbital has three tag lineages (`v*` / `cli/v*` / `orb/v*`) that a single GitHub release list flattens by date. GitHub Release bodies are **generated from the file**, never the reverse. This reverses an earlier "no CHANGELOG until versioned releases ship" decision — releases have been shipping since v0.0.1 and that precondition went unnoticed. Majority practice among comparable projects keeps the file in-repo (Kubernetes `CHANGELOG/`, Rust `RELEASES.md`, Django `docs/releases/`, Terraform, Prometheus).
- **`ROADMAP.md` is a ONE-PAGER: milestones, not work items.** It carries a **Timeline** gantt (the arc + current phase, at the top — it is the only element showing shape over time, so it orients before the detail does), a **Status** table, and **Next up** (one line each, linking out). **No "recently shipped" section** — a roadmap is forward-looking by convention, and shipped work belongs in `CHANGELOG.md` alone; two records of the same thing drift. **An entry that needs a paragraph does not belong there** — spike definitions live in `docs/planning/backlog.md`, designs in `docs/proposals/`, technical debt in `docs/planning/debt.md`. Split 2026-08-28, when ROADMAP had reached 233 lines and 57% of it was debt + spike essays, burying the milestone view it exists to give. The audience is a principal engineer or manager asking "where are we"; anything they'd scroll past belongs elsewhere. Every comparable project converged on this shape (Kubernetes KEPs, Rust RFCs, Django DEPs — thin strategic doc + one document per feature + tracker for debt).
- **Filenames: ALL-CAPS only at repo root, kebab-lowercase everywhere else.** `README.md`, `ROADMAP.md`, `CLAUDE.md` are caps because uppercase sorts first in `ls` and GitHub surfaces them — a real convention with a mechanical reason. `docs/reference/*.md` is the one deliberate exception: caps signals "domain authority." Everything else (`docs/planning/debt.md`, `docs/proposals/history-and-undo.md`, `docs/testing-strategy.md`) is lowercase. Caps in a subdirectory is cargo-culting the look without the reason, and reads as machine-generated.
- **Design proposals live in `docs/proposals/` and are WIP. When one is implemented, fold its decisions into `docs/reference/<DOMAIN>.md` and DELETE the proposal.** *(Renamed from `docs/spikes/` 2026-11-18.)* The repo is public, so a proposal follows the adopter-agnostic rule: no company-internal systems, customers, sites or `.local/` links. Name files by topic (`history-and-undo.md`), never by spike number — the backlog's "Spike N" labels are tracker IDs. Carry a `**Status:**` line from the KEP-style set **Proposed / Accepted / Implemented / Rejected**, plus detail where it helps ("Accepted — partially implemented"), so a partially-shipped design says so. Leaving a *settled* design marked as open is a status lie: Spike 11 shipped 2026-06-05, and by the time it was folded (2026-08-24) its doc still specified two flat roles and a DGraph `@auth` service token that `reference/AUTH.md` explicitly forbids — a future session could have implemented the forbidden thing. Do **NOT** promote a finished proposal to a standalone `docs/<topic>-design.md` — that recreates the `docs/decisions/` ADR discoverability gap removed 2026-07-07, just with a new filename. **One entry point per domain:** decisions inline into the domain reference doc; oversized material (sequence diagrams, algorithm walkthroughs) may remain a companion file **only if the domain doc links it**. git history preserves the deliberation.
- **Do not replace DGraph** — chosen deliberately; RDF model fits configuration items naturally
- **Do not switch to Redis** — Valkey chosen over Redis due to licensing
- **Do not use `schollz/progressbar` alone for spinners** — indeterminate mode causes terminal jitter; use `briandowns/spinner` for spinners and `schollz/progressbar` for determinate progress bars
- **Do not prescribe a data transport mechanism** — orbital's contract ends at the export API (`json.gz` + `schema.gz`). How that payload is transported, packaged, or stored is the consumer's concern.
- **Report intake API is transport-agnostic** — how reports travel from edge to orbital is the deployment layer's concern. Do not couple the intake API to any specific transport.
- **Do not proxy Ratel through orbital** — Ratel is a React SPA with `PUBLIC_URL=/`; webpack bakes absolute paths that bypass any sub-path reverse proxy. Correct solution: dedicated DNS hostname with its own Istio VirtualService. Until then, show a todo toast when the link is clicked.
- **PLM and ITSM integrations are out of v1 scope** — vendor selection in progress. Design behind Go interfaces when the time comes.
- **Network infrastructure config items are out of v1 scope** — VLANs and general network IPs are owned by an external system. Functional IPs tied to specific workloads (Tinkerbell, K8s control plane) are in scope as properties or dedicated nodes — discuss before adding.
- **ConfigBundle is a separate project, built after orbital** — orbital's APIs (export, divergence intake) are the contract. ConfigBundle is designed around orbital's APIs, not the inverse. Do not add ConfigBundle awareness to orbital.
- **Orbital is the sole OCI producer** — no downstream system needs registry write credentials. See `docs/reference/OCI.md` for bundler/signing details.
- **Product naming: "Orbital" (cloud) / "Orb" (edge) — this is the north star.** Do not use "Orbital Edge" or conflate the two. Orb is a purpose-built edge agent, not a deployment variant of Orbital. `AppName: "Orbital"` in orbital handlers; `AppName: "Orb"` in orb handlers.
- **`actorFromContext(c echo.Context) string` is the canonical identity helper** — in `internal/handler/actor.go`. Prefers email over display name. All handlers recording "created by" or "actor" must call this. Never inline `c.Get("user_name")` / `c.Get("user_email")` in new handlers. `ui.go` is the only legitimate exception.
- **REST query params are camelCase and time windows are `<field>_gte` / `<field>_lte`** — one vocabulary across every orbital and orb endpoint; rules in `docs/reference/REST-API.md`.
- **REST API convention: operation-centric triggers, resource-centric jobs** — orbital is GraphQL-first for CRUD; REST endpoints exist for async operational workflows **and for server-derived read views GraphQL can't serve** (`/graphql` passes through to DGraph, so orbital cannot add a field to it): `GET /api/v1/audit-log`, `POST /api/v1/export/preview`, `GET /api/v1/schema/graph`. Trigger endpoints create a job and return a job ID. Do not create resource-centric paths for operations that have no corresponding GET/PUT/DELETE.
- **Local dev defaults must point to local services** — `OCIRegistry`, `S3Endpoint`, `S3Bucket`, `S3AccessKey`, `S3SecretKey` all default to local Docker Compose services. Production credentials must never appear as code defaults.
- **All Docker Compose images must use pinned versions** — no `latest` tags. Look up the actual release tag from the project's GitHub releases.
- **`cosign.key` lives at `deploy/local/cosign.key`** — never at the project root. Local dev secrets live alongside local dev config. Gitignored via `deploy/local/*.key`. The compose file mounts it at `./cosign.key:/app/deploy/local/cosign.key:ro`.
- **`schema/VERSION` is the authoritative schema version label** — single line (e.g. `v1`). Bumped manually on DGraph-relevant schema changes only. Comments, whitespace, and formatting changes to `schema/schema.graphql` do NOT bump it.
- **`schema/schema.graphql` is the production schema** — was `schema-demo.graphql`; renamed 2026-06-07. All references must use `cfg.SchemaPath` (env: `ORBITAL_SCHEMA_PATH`, default `schema/schema.graphql`). Never hardcode the path.
- **GraphQL proxy strips `orbId` from variables only when the query doesn't declare `$orbId`** — `orbIdIsQueryVar := strings.Contains(req.Query, "$orbId")` controls this. If the query declares `$orbId`, stripping it causes a DGraph "must be defined" error. Both inline-literal and declared-variable patterns must work.
- **Per-component versioning across binaries** — server tags as `v*` (existing lineage), orbctl as `cli/v*`, orb as `orb/v*`. Makefile derives each via `git describe --match`/`--exclude`. Each build target injects its own value into `internal/version.Version` at link time. Same package var, different injected values per binary. Do NOT re-unify under a single tag scheme — CLI version conflation with server version was the problem this solves.
- **CLI binary is `orbctl`, source lives in `cmd/orbctl/` and `internal/orbctl/`** — follows the `kubectl`/`istioctl`/`etcdctl` convention. Distinguishes the CLI from the `orbital` cloud daemon and the `orb` edge daemon. One CLI targets both — there is no per-app CLI. Future auth divergence (e.g. orb gaining its own IdP) is handled via context profiles in `orbctl`, not a forked binary. Tag scheme stays `cli/v*` (don't churn tag history).
- **K8s probes: readiness only, always-200 `/healthz`** — both orbital and orb expose `GET /healthz` that returns `{"status":"ok"}` 200, registered before any auth middleware. K8s manifests configure `readinessProbe` against it. Do NOT add `livenessProbe` and do NOT make `/healthz` depend on downstream services (DB, DGraph). Probes are footguns: a DB-checking liveness causes restart loops on transient backend failures, making debugging impossible. Readiness toggles traffic; liveness kills the process. The right separation is K8s observing reachability, while orbital handlers surface backend health to the caller.
- **GraphQL endpoint is `/graphql` in both apps** — orbital and orb both register the proxy at `/graphql`. This follows the GraphQL community convention (GitHub, GitLab, NetBox, Apollo): GraphQL is not versioned by URL because schemas evolve via field deprecation. `/api/v1/` is reserved for REST endpoints where version semantics matter. `GraphQLPath` in `layout.UIConfig` must match. Do NOT put GraphQL under `/api/v1/`.
- **Swagger docs are always regenerated via `swag`, never hand-edited** — `docs/swagger.yaml`, `docs/swagger.json`, `docs/docs.go` (and the `docs/orb/` equivalents) are generated artifacts. Run `make docs` after changing any `@Router`, `@Tags`, or `@Summary` annotations in either app — it regenerates both. Direct edits to the generated files will be overwritten.
- **Swagger bodies must be self-documenting typed DTOs, never `@Param body body object`** — external services consume these APIs; a loose `object` renders as an empty `{}` with no field docs. Always: (1) define a named DTO (e.g. `exportRequest`) and reference it `@Param body body exportRequest true "..."`; (2) give every field an `example:"..."` tag + doc comment (these become the Example Value + descriptions); (3) mark required fields with `validate:"required"` — adds them to the spec's `required` array (red asterisk). The `validate` tag is **documentation-only**: no validator runs, the handler's own `if x == "" { 400 }` check is the real enforcement — use `validate`, not `binding` (Gin convention; this is Echo). Same rule applies to responses: prefer named types over `{object} map[string]string`. Request bodies converted 2026-07-23 (export/restore/import/backup); response-model sweep (the ~65 `{object} map[string]string` annotations) is tracked in ROADMAP Post-MVP.
- **Deployment manifests: kustomize overlays are canonical** — `deploy/base/` + an overlay under `deploy/overlays/` is the deploy path. **Overlays are local and gitignored** (like edge site overlays): they carry environment values and sit next to secrets, and a committed `secrets.yaml.bak` once published dev credentials. Never commit an overlay. Raw manifests in `deploy/legacy/` exist for historical reference only. Do not add new raw manifests to `deploy/legacy/`; new resources go in `deploy/base/` and are patched per-overlay if they vary. See `deploy/README.md`.
- **Tests validate the deployable artifact, not dev-only code paths** — when a test needs functionality that only works in the container (e.g. `dgraph live` requires the binary, which orbital's multi-stage Dockerfile bakes in), the answer is "run the container under test," not "add a host-mode backend so `go run` can simulate it." Dev-only backends (the deleted `DockerBackend`/`DockerRestoreBackend`) are tempting because they unblock fast iteration, but they create a parallel code path that smoke can validate while production never executes. `make release-check` builds the actual orbital + orb images and runs them as containers against the local stack — that's the only way to validate what ships. `make run-orbital` / `make run-orb` stay as `go run` for fast iteration; restore + import flows fail under `go run` because dgraph isn't on PATH, and that's the correct trade-off.
- **Single `Dockerfile`, two targets** — `docker build --target=orbital -t orbital:local .` and `docker build --target=orb -t orb:local .` produce the two deployable images from one Dockerfile. The shared `runtime-base` stage (alpine + tools + web/ + schema/ + dgraph binary) guarantees both images stay in lockstep. Default target is `orbital` (last `FROM`) so `docker build .` and `make push` behavior is unchanged. Do not fork into per-app Dockerfiles — divergence drift is the reason this was consolidated.
- **`make release-check` is the pre-release gate, not "smoke"** — industry convention: smoke = shallow sanity check (seconds). Our 22-min build-images + start-containers + seed + publish→import→restore flow is the opposite. It validates the deployable artifact end-to-end. Use `release-check` for pre-release validation; reserve `smoke-aks` for shallow post-deploy probes.
- **Access log captures `request.id` + GraphQL operation name; UA only at login events** — `internal/middleware/logger.go` writes `request.id` (from Echo `RequestID` middleware), `graphql.operation.name`/`graphql.operation.type` (set by `graphql.go` handler). `user_agent.original` is NOT in access logs — UA is captured in `loginSuccess`/`loginFailed`/`logout` audit events only (Stripe/Datadog convention: log volume + UA correlation belongs at session boundaries). Status escalates log level: 5xx → ERROR, 4xx → WARN, else INFO. Do not re-add UA to access logs.
- **`orbId` is always conventional, never random: `<namespace>:<kind>-<natural-key>`** — `type` = the ConfigItem type name LOWER-CASED (`networkdevice`, `networkadapter`, `networkinterface`, …) — following Kubernetes, whose resource names concatenate (`poddisruptionbudgets`) and never hyphenate. The placeholder is `{type}`, **not** `{kind}`: in GraphQL `kind` already means a type's CATEGORY (`__Type.kind` = SCALAR/OBJECT/INTERFACE/…). Renamed 2026-10-14. An `orbIdSuffix:` annotation overrides the default, which is how irregular tokens (`idrac`, `scp`, `etcd-backup`) stay correct; `natural-key` = the entity's stable real-world identifier(s) — a device serial, or an owner key + local id (serviceTag + Redfish FQDD; device serial + port). **Never a UUID/random value** — a derivable orbId is what makes upserts idempotent and lets clients construct ids without a lookup. `orbId` is **`@id(interface: true)`** on the `ConfigItem` interface as of **schema v8 (2026-09-17)**, so cross-type uniqueness is now enforced by DGraph and not only by the `<kind>-` prefix convention — a second type reusing an orbId is refused (*"already exists for field orbId in some other implementing type of interface ConfigItem"*). Before v8 it was a bare `@id`, which DGraph scopes **per implementing type**. ⚠️ **The constraint is NOT retroactive** — the schema alter succeeds with duplicates already stored, without scanning or rejecting them, so applying it to a graph never proves that graph is clean. Run the audit in `docs/reference/DGRAPH.md` § orbId convention before applying it anywhere and after any bulk import; blue passed 2064/2064 with 0 collisions before v8. **Keep following the prefix convention regardless** — it is what makes an orbId readable and derivable, and the constraint is a backstop, not a substitute. **Adding a new ConfigItem type REQUIRES defining its orbId convention** (per-type table in `docs/reference/DGRAPH.md`; checklist in `docs/playbooks/add-configitem.md`). Network types adopted this 2026-08-11 (`network-device-`/`network-adapter-`/`network-interface-`); **Server adopted `server-<serviceTag>` 2026-08-12** (natural-key = the vendor's stable chassis identifier — **Dell: Redfish `ComputerSystem.SKU`**, i.e. the Service Tag; **Supermicro: `ComputerSystem.SerialNumber`**. **NOT Dell's `SerialNumber`**, which is a different value on 15G+ — R650 reports SKU `CFRHDX3` and SerialNumber `MXFC400359006Z`; `Server.serialNumber` stores the latter and is never an identity key. **Never Redfish `AssetTag`**, which is org-assigned and can be empty → breaks scan-idempotency); Rack/IPAddress still use legacy bare keys and migrate when next touched — do NOT special-case network types as the exception, the whole graph is meant to converge on this.

## Go Conventions

- **Error wrapping** — use `fmt.Errorf("...: %w", err)`; never discard or log-and-return
- **Context** — always the first argument: `func Foo(ctx context.Context, ...)`
- **Constructors** — named `New[Type]`, e.g. `NewServer`, `NewClient`
- **`cmd/` is thin** — entry points only; all logic lives in separate packages
- **Tests** — table-driven with `t.Run`; avoid test helpers that obscure failure sites
- No `init()` functions — exception: Cobra command files in `internal/cli/` may use `init()` to register subcommands and flags
- No global variables
- No `panic()` outside of `main()`

## Development Status

Early-stage project. The Go module is initialized at `github.com/armada/orbital`.
