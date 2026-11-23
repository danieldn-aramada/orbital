# Migrations

> **Audience:** anyone changing an ent schema, bumping `schema/VERSION`, or deploying orbital.

Read this before: adding a PostgreSQL migration, changing `schema/schema.graphql`, or touching `orbital migrate`, the migrate Job, or startup migration.

`orbital migrate` brings both stores to what the binary expects, then exits. It holds PostgreSQL advisory lock `5555100004` across both stores (wait bounded by `ORBITAL_MIGRATION_LOCK_TIMEOUT`, default `5m`), and runs:

1. **PostgreSQL:** pending files from `ent/migrate/migrations/`, embedded in the binary, applied by golang-migrate.
2. **DGraph:** the schema at `ORBITAL_SCHEMA_PATH` applied to `DGRAPH_ADMIN_URL` when it differs from DGraph's, unless DGraph is on a newer `schema/VERSION`.

It has two callers:

| Caller | When | PostgreSQL fails | DGraph fails |
|---|---|---|---|
| The migrate Job (`deploy/base/migrate/`) | Before the Deployment changes | Job fails; previous pods keep serving | Same |
| Server start | Unless `ORBITAL_STARTUP_MIGRATION_ENABLED=false` | Refuses to start | Logs `DGraph schema NOT applied; serving anyway` and serves |

With startup migration off, the server never migrates: PostgreSQL behind the binary stops startup with a message naming `orbital migrate`, and DGraph behind only produces the existing drift warning. Locally, the compose `orbital-migrate` service runs before `orbital`, and `make run-orbital` migrates at start.

Every line either caller writes about a migration carries `logger=migrator` (`migration.LoggerName`; the convention is in [`OBSERVABILITY.md`](./OBSERVABILITY.md)). How to run the Job under kubectl, Argo CD, Flux and Helm, and how to read its log, is in [`deploy/README.md`](../../deploy/README.md) § Database migrations and step 8.

## PostgreSQL

- **Generate** with `make migration name=<name>` (needs `make up`). It diffs the ent schema against the directory through ent's Go API and writes a golang-migrate `.up.sql` plus `atlas.sum`. Hand-written SQL: `make migration-new name=<name>`, then `make migration-hash` after editing. `TestMigrationDir_SumMatches` fails when `atlas.sum` is stale.
- **Each file runs as one transaction.** A failure rolls the file back and marks the store dirty; every later run refuses until `orbital migrate force postgres <last good version>`.
- **Write files that are safe while the previous release still serves**, because the Job runs before the old pods stop. Forward only, no down files: back up before deploying. Expand, then contract. `CREATE INDEX CONCURRENTLY` sits alone in its own file, since it cannot run inside a transaction.
- **A file adding a foreign key or `NOT NULL` to a populated table starts with a precondition**, so a bad row fails the Job with a count and a remedy instead of a raw constraint error (the v0.0.23 crashloop). Fix the rows with DML earlier in the same file if the fix is deterministic:
  ```sql
  DO $$ DECLARE n bigint; BEGIN
    SELECT count(*) INTO n FROM child c WHERE NOT EXISTS (SELECT 1 FROM parent p WHERE p.id = c.parent_id);
    IF n > 0 THEN RAISE EXCEPTION 'precondition failed: % orphan row(s) in child.parent_id; fix them before adding the FK', n; END IF;
  END $$;
  ```
- **ent cannot rename.** Expect a renamed type or field to come out of `make migration` as a drop plus a create; edit the file into an `ALTER … RENAME` by hand, then `make migration-hash`.
- **The first file is the baseline** (`20261120225631`). A database with orbital's tables but no `schema_migrations` is adopted automatically: ent's additive auto-migration and the approvals backfill run once, then the baseline is recorded without running it. That only works while the newest file is the baseline; after that such a database is refused with *"upgrade through the first release with migration N"*.
- **Integration tests build their schema by migrating** (`testutil.MigrateE`). `TestMigrations_EveryEntFieldHasAColumn` fails when an ent field has no column afterwards.
- ⚠️ **golang-migrate's pgx driver closes the `*sql.DB` it is given.** Pass it a fresh `orbitaldb.SQLDB(pool)` wrapper, never the shared one (`migrationConfig` in `cmd/orbital/main.go`).
- **Orb's SQLite is not covered.** `internal/orb/store/db.go` still runs ent's `Schema.Create`; `orb.db` is a cache of imported state, recoverable by re-importing.

## DGraph

- **Version-gated.** The version DGraph is on is recorded on one DQL-only node (`orbital.schema.version`), invisible through `/graphql` and carried by DGraph's export and restore. Each run compares it with the image's `schema/VERSION` and the live schema with the file, byte for byte (DGraph stores the schema verbatim; checked on v24.1.4 and v25.3.1):

  | DGraph recorded | Action |
  |---|---|
  | Nothing, or older than the image | Apply if the schema differs, then record the image's version |
  | Same as the image | Apply if the schema differs; otherwise send nothing |
  | Newer than the image | Leave DGraph alone; WARN `not downgrading` |

  Rolling an image back therefore keeps the newer schema, which under expand-then-contract still holds everything the older code queries; re-applying the older one would orphan the nodes of any type it lacks. A `VERSION` not of the form `vN`, in the image or in DGraph, is an error and nothing is applied.
- **Removing a type or field works** — the whole file is applied, so it leaves the GraphQL API — but **the data underneath stays**: applying a schema never deletes triples. Dropping a DGraph type or predicate (`drop_op` `TYPE`/`ATTR`) is never automatic.
- **Bump `schema/VERSION` with every DGraph-relevant change.** A change shipped without a bump is still applied, with a WARN (`dgraph schema changed without a VERSION bump`), but an image rolled back to the same version can then re-apply the older text.
- ⚠️ **DGraph refuses a schema with HTTP 200** and an `errors` array, and answers `Server not ready` / `Please retry again` the same way for a few seconds after it starts. `dgraphschema.Apply` reads the body; the migration retries the not-ready answers and connection errors for 30 seconds, and fails at once on anything else.
- **A hand `curl` to `/admin/schema` does not update the record.** The next run compares the schema text, so it re-applies the image's file if the two differ; it does not know the hand-applied version.
- **Data migrations are not automated.** A rename or a link move still needs a hand-run copy after the schema is applied; the steps per version are in [`DGRAPH.md`](./DGRAPH.md) § Schema rules. Automating them: [DGraph data migrations](../proposals/dgraph-schema-migrations.md).
- ⚠️ **Restore applies the schema itself, with a status-only check**, so it reports success when DGraph refuses the schema. Tracked in [`debt.md`](../planning/debt.md).
- **Not touched:** scratch, which every export wipes and re-schemas, and orb, whose import drops all and loads an already-migrated export.

## Settled Decisions

- **golang-migrate applies; ent's Go API generates.** *(2026-11-20.)* The Atlas CLI ent recommends is proprietary in its default build, and the open-source build cannot generate from ent or lint. golang-migrate is MIT, pure Go, and was used the same way by two ent-based peers. Migration linting was dropped with it.
- **A pre-deploy Job plus a startup backstop, not an init container.** *(2026-11-20.)* Under `strategy: Recreate` an init container runs after the old pods have stopped, so a failed migration is a full outage; a Job that fails leaves the old release serving. Server start runs the same routine for tooling that skips the Job. Revisit if orbital moves to `RollingUpdate`.
- **`ORBITAL_STARTUP_MIGRATION_ENABLED` is an ops toggle, default `true`.** It earns its place for adopters whose app role may not run DDL, or who allow schema changes only in a change window. Off with PostgreSQL behind, the server refuses to start rather than run against a schema it does not match.
- **The DGraph schema is version-gated, not applied on every start or only when DGraph lacks a declaration.** *(2026-12-15.)* Applying only what DGraph lacked missed removals; applying whenever the text differs would let a rolled-back image re-apply its older schema and orphan the nodes of types it lacks, the failure that took out the inventory page on 2026-09-25. The record lives in DGraph rather than PostgreSQL so a restored backup brings its own version back.
- **DGraph never stops the server.** *(2026-12-14.)* A DGraph that is down or refuses the schema degrades pages; refusing to start takes all of them down. Same reasoning as CLAUDE.md's probe rule: a downstream failure degrades, it does not kill the process.
- **The schema is read from `ORBITAL_SCHEMA_PATH` at run time, never embedded.** *(2026-12-14.)* `VERSION` is read beside it. The schema may move to its own repository, so whatever ships it must be able to supply the file without rebuilding orbital. PostgreSQL migrations stay embedded: those tables are orbital's own.
