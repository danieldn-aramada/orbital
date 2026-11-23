# DGraph data migrations

**Status:** Accepted — partially implemented. Applying the schema on deploy shipped 2026-12 and is documented in [`reference/MIGRATIONS.md`](../reference/MIGRATIONS.md). Data migrations, below, are not started.
**Date:** 2026-11-18, trimmed 2026-12-15.
**Question:** How does a rollout copy the data a schema change needs, without a hand-run script per environment?

---

## 1. The problem

A rename or a moved link is a new DQL predicate. The schema now applies on deploy, but the data copy is still a hand-run script on every DGraph, and until it runs the new field reads `null`. Three versions needed one:

| Version | Copy | Why it is hard |
|---|---|---|
| v20 | `NetworkDevice.serial` → `serialNumber`; `IPAddress.kubernetesNodeIpv4` → `kubernetesNodeIPv4` | The old fields are gone from the GraphQL schema, so a copy for an old backup must read them with DQL |
| v21 | `Server.kubernetesNode` → `Server.kubernetesNodes` | A uid-edge copy. Every single-upsert DQL form tried on DGraph v25.3.1 cross-multiplied or silently wrote nothing |
| v24 | Cables on `connectedNetworkDevice` + `connectedNetworkDevicePort` → `connectedNetworkInterface` | Finds the switch's port by switch and name, creates it if missing, clears the old fields, and refuses on ambiguity before any write |

## 2. Requirements

1. **Express all three**, including v24's lookups, creates and refusal checks.
2. **Migrations ship beside the schema, as input, not compiled into the binary.** The schema may move to its own repository; a migration that needs a matching orbital release would tie the two together.
3. **Reads may use DQL**, for predicates the current GraphQL schema no longer declares.
4. **A data step fills only what is absent.** The first run on a graph where the copy was done by hand changes nothing, and a rerun after a partial failure finishes the job.
5. **The record of applied steps travels with backups**, so restoring an older backup runs the steps it lacks. A DQL-only node does this: it is invisible through `/graphql` and survives a schema apply, export and restore (verified on DGraph v25.3.1).
6. **Restore and migrate never run together.** Restore takes the migration lock before `drop_all`.
7. **Expand, then contract** ([parallel change](https://martinfowler.com/bliki/ParallelChange.html)). A rename ships as *expand* (add the field, copy the data) and, a later release, *contract* (`drop_attr` the old predicate). A rollback works because the previous image still runs on the expanded schema.

## 3. Open questions

- **Audited or direct?** Through `writeToDGraph`, as a `system:migration` actor, every write is stamped and audited, as [`audit-model.md`](../audit-model.md)'s single write chokepoint promises, and per-node history would record it once that ships ([history and undo](history-and-undo.md)). Direct DQL is simpler and leaves no record. Through the write path, a migration meets the approval gate, and [`CHANGE-CONTROL.md`](../reference/CHANGE-CONTROL.md) allows no second exemption.
- **What is a migration file?** Go functions compiled into orbital break requirement 2. A declarative query-then-mutation file cannot express v24. An embedded script language (for example Starlark: pure Go, BSD-3) meets both, at the cost of a new dependency.
- **When can a contract step run,** given orbs may lag? It needs a signal for the oldest orb still in service. After it, migrations that read the old predicate need a version floor for old backups.
- **Schema safety classes in CI.** Fail a schema change without a `schema/VERSION` bump, or a breaking change without a data step. Needs CI and a GraphQL parser ([GraphQL AST](graphql-ast-parse.md)).
