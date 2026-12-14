# DGraph Reference

Read this before: DGraph schema changes, query/mutation work, export/import, seeding, blue-green operations.

## Settled Decisions

- **Removing a type from `schema.graphql` does NOT remove its nodes, and orbital reports the leftovers rather than deleting them.** *(Added 2026-09-25.)* DGraph applies the new schema happily; the nodes keep their `dgraph.type`, stay reachable through `queryConfigItem` (the `ConfigItem` interface still matches them), and every field on them — `__typename` included — resolves to nothing. The relational equivalent is dropping a table and leaving its rows. **A single such node took out the whole inventory page**: DataTables treats a missing column as fatal and blocks with an `alert()` naming only its own documentation.
  `dgraphschema.Orphans` detects it — at boot as an **ERROR**, and on the Schema page — and **never deletes**. "Make the schema apply succeed by removing data" is a silent loss, and orbital surfaces divergence rather than auto-resolving it.
  ⚠️ **Detection is driven by the DATA, not by diffing two schema texts.** Comparing shipped against live finds nothing, because the orphaning type is normally absent from *both* — removing it from the file and applying that file is exactly how nodes get stranded. The query asks DGraph for every ConfigItem node that is **none of the declared types**; the residue is precisely the orphans. An empty or unparseable schema must report **nothing**, since the complement of "no declared types" is the entire graph.
  This corrects `Drift`'s long-standing rationale for checking one direction only — *"predicates present in DGraph but not in the shipped file are harmless"* — which holds for a **field** and fails for a **type**.
  **Orbital-wide, not orb:** orb's graph is always a subgraph of orbital's, so a clean orbital implies a clean orb. `scripts/seed-dgraph.sh` is deliberately out of scope — it is break-glass, out-of-band tooling.

- **A DQL delete does NOT maintain `@hasInverse` — clear the surviving parent's edge yourself.** *(Added 2026-09-23.)* `@hasInverse` is a GraphQL-layer construct: DGraph keeps the two forward predicates in step only for mutations through its **GraphQL** endpoint. Orbital's cascade delete (`bulkDeleteGuarded`) is a **DQL** upsert — deliberately, because that is the only way to get a version-guarded CAS — so an `S * *` delete clears the child and leaves the parent's list edge pointing at an empty uid.
  ⚠️ **The consequence is not cosmetic.** Any later GraphQL query that walks that edge and selects a non-nullable field fails **entirely**, because DGraph propagates the error to the root: *"Non-nullable field 'orbId' (type String!) was not present in result from Dgraph."* The export subgraph query is exactly that shape, so **one cluster delete permanently broke export for its whole data centre** — while the delete returned `200` with a correct audit event, and the damage surfaced later, in a different subsystem, in an error naming neither the delete nor the node. Eight such corpses accumulated on `colo-galleon`, one per e2e run, unnoticed until someone tried to export.
  **Rule:** any DQL write that removes a node must also remove the edges held by nodes that **SURVIVE** it, in the same transaction. Only survivors matter — when both ends are deleted the stale edge sits on a tombstone and is unreachable, which is what keeps this to a handful of cases rather than all 28 `@hasInverse` pairs. Today: `DataCenter.kubernetesClusters` (cluster delete); `DataCenter.servers`, `Rack.servers`, `KubernetesNode.server` (server delete); none for a data centre, which is the top of its own subgraph. `TestDelete_LeavesNoDanglingParentEdge` reproduces the failure and is verified to fail without the fix. The same obligation applies to **any** new DQL write path, not just deletes.

## Schema rules

- **A DQL predicate is namespaced by the type that DECLARES the field, not by the row's concrete type.** *(Added 2026-10-04.)* `nodes` is declared on the `KubernetesCluster` INTERFACE, so the predicate is `KubernetesCluster.nodes` and **`EksaKubernetesCluster.nodes` does not exist**. Writing the wrong name removes nothing and reports nothing — the delete succeeds and the survivor is still pointing at a tombstone. Verified against the live DQL schema: of the `*.servers`/`*.nodes`/`*.kubernetesClusters` predicates, only `KubernetesCluster.nodes` is interface-namespaced, which is exactly why three hand-written edge lists got away with using the concrete type for years. Resolve it by walking the interfaces the type implements and using the first whose own field list carries the name.
- **`!` means non-null, never ownership.** *(2026-10-07.)* What a page deletes is its `subgraph:` (UI.md). Every non-null relationship needs an `@hasInverse` partner so the delete preview can spot orphans (`TestEveryNonNullEdge_HasAnInverse`).
- Schema changes must be **backwards compatible** — orbs may lag orbital by versions. Safe: new types, new nullable fields. Breaking: removing/renaming types or fields, adding non-null fields to existing types.
- **v20 broke that rule deliberately** *(2026-11-08)*, renaming `NetworkDevice.serial` → `serialNumber` and `IPAddress.kubernetesNodeIpv4` → `kubernetesNodeIPv4` so the schema names things one way. ConfigBundle uses neither field.
  - A rename is a **new DQL predicate**: apply the schema, then copy each value to the new predicate on every DGraph. Until then the renamed fields read `null`. v20's one-off copy is in git history: `git show 0ac6655:scripts/migrate-schema-v20.sh`.
  - The old predicates are left in place, unreachable through GraphQL. `drop_attr` them once the copy is verified; that is irreversible.
- **v21** *(2026-11-23)* moved `@hasInverse(field: server)` to the new `Server.kubernetesNodes`; `Server.kubernetesNode` stays, deprecated and no longer updated. After applying v21, copy each existing link (one JSON object per server — a uid-variable upsert cross-multiplies):
  ```bash
  curl -s $DG/query -H 'Content-Type: application/dql' -d '{ q(func: has(Server.kubernetesNode)) { uid Server.kubernetesNode { uid } } }' \
  | jq -c '{set: [.data.q[] | {uid, "Server.kubernetesNodes": [{uid: .["Server.kubernetesNode"].uid}]}]}' \
  | curl -s "$DG/mutate?commitNow=true" -H 'Content-Type: application/json' -d @-
  ```
- **v24** *(2026-12-13)* makes `NetworkInterface.connectedNetworkInterface` its own `@hasInverse`: a cable is written on one port and DGraph sets, and on re-cabling clears, the other end. After applying it, move each cable stored the old way (`connectedNetworkDevice` + `connectedNetworkDevicePort`): find the switch's port by switch and port name (older graphs key ports `network-interface-…`), create it as `<ns>:networkinterface-<switch serial>-<port>` only if missing, set `connectedNetworkInterface` to it, remove the old two fields. Go through orbital's API so each move is audited, and stop on a switch without a serial or two ports naming one switch port.
- **v26** *(2026-12-14)* renames `KubernetesCluster.cfTunnelId` → `cloudflareTunnelId`. After applying it, copy each value to the new predicate, then `drop_attr` the old one once verified:
  ```bash
  curl -s $DG/query -H 'Content-Type: application/dql' -d '{ q(func: has(KubernetesCluster.cfTunnelId)) { uid KubernetesCluster.cfTunnelId } }' \
  | jq -c '{set: [.data.q[] | {uid, "KubernetesCluster.cloudflareTunnelId": .["KubernetesCluster.cfTunnelId"]}]}' \
  | curl -s "$DG/mutate?commitNow=true" -H 'Content-Type: application/json' -d @-
  ```
- `id: ID` must be declared on the `ConfigItem` interface — DGraph does not auto-expose internal UIDs via GraphQL without it. Without it, `getDataCenter(id: $id)` queries fail. Always keep it.
- **`@id` on `orbId` is the API-immutability mechanism — load-bearing for external consumers.** DGraph's schema generator excludes `@id` fields from the auto-generated `XPatch` input type, so `updateServer(filter:{...}, set:{orbId:"..."})` is rejected at schema-validation time. ConfigBundle (cb-controller) uses this property as the basis for SSA list-map identity across the cloud → edge boundary — see `~/armada/configbundle/docs/plans/server-identity-orbid.md`. Do NOT remove `@id` from `orbId` and do NOT add custom mutations that bypass DGraph's auto-generated Patch by allowing `orbId` to be set on existing nodes. orbId format (`<namespace>:<entity>`) is also part of this contract — changing the separator or format forces a coordinated migration in every downstream CR.
- Applying a GraphQL schema to DGraph is **additive at the RDF predicate layer**. Removing a field from GraphQL does NOT delete underlying RDF triples — data persists but is no longer queryable. To permanently remove a field and its data: `POST /alter {"drop_attr": "<predicate_name>"}`. This is irreversible.
- `cfg.SchemaPath` is the authoritative schema file path — default `schema/schema.graphql`. All handlers (export, backup, schema UI) read from this env-configurable path. Never hardcode the path directly.
- `make seed` applies schema to both DGraph instances — blue (`:8080`) and scratch (`:8081`) via `apply_schema` in `scripts/seed-dgraph.sh`. The integration suite's own cluster (`:8083`) is deliberately NOT seeded here, and `make seed` must not touch it — nor it, blue. **No `TestMain` applies the schema to `:8083`** (an earlier version of this line claimed one did); `make test-integration` does it, right after starting the cluster. That cluster is behind the compose `test` profile and is NOT started by `make up`, so it is empty on every first run — introspection-driven tests fail with *"no GraphQL schema in Dgraph"* if the schema step is skipped. A direct `go test -tags=integration` against a fresh cluster needs the same apply by hand.
- **Orbital does NOT re-apply `schema.graphql` to DGraph on startup — a schema-bumping image deploy does NOT reach the running DGraph by itself.** Schema is applied only by `make seed`, restore, export-to-scratch, and orb import. Deploying an image whose query requests a new field against a DGraph still on the old schema makes the query error → zero rows → 404 / silently-truncated render (real burn 2026-07-27: v0.0.25's cluster query added `retentionDays`, AKS DGraph was still v3 → every cluster 404'd, then the edit modal vanished). **Deploy step for any `schema/VERSION` bump:** after the image rollout, apply the schema to the active (blue) DGraph — `kubectl port-forward svc/<blue>-alpha 8080:8080` then `curl -X POST localhost:8080/admin/schema -H 'Content-Type: application/graphql' --data-binary @schema/schema.graphql`. Additive changes (new nullable fields) are non-destructive; do this before/with the rollout, not after users hit 404s.
- **The two existing apply paths read DIFFERENT files, and nothing reconciles them.** A **restore** applies the schema baked into the *running image* (`restore.go:502` → `applyBlueSchema`, reading `cfg.SchemaPath` inside the container); **`make seed-aks-dgraph`** applies the one in your *local working tree* (`seed-aks.sh` → `seed-dgraph.sh:40`). Seeding a cluster from a checkout that is ahead of the deployed image silently puts DGraph on a schema the running code does not expect — and the reverse leaves a newer image querying fields DGraph lacks. **Before seeding a cluster you did not just deploy to, check which image is running.** Not hypothetical: the 2026-07-27 outage above is the same mismatch, arrived at by skipping the apply rather than by applying the wrong file.
- **A direct `/admin/schema` apply does NOT update the schema version orbital records in PostgreSQL.** Orbital tracks the active version in the `schema_versions` table; a raw `curl` to `/admin/schema` — including the deploy step above — moves DGraph without touching that record, so the `/schema` page can report a mismatch against a DGraph that is in fact correct. Reconcile with a backup/restore cycle.
- **Enums are a GraphQL-layer constraint only — they are NOT enforced on data at rest.** DGraph serializes enum values as strings (`DataCenter.model` is `type: string, tokenizer: [hash]` in the DQL schema); `dgraph live` writes DQL predicates directly and never sees the GraphQL schema. So restore, orb import, and any live-loader path can land a value outside the enum. **Verified 2026-09-17 on local blue, dgraph v25.3.1:** a DQL `set` of `"Galleon"` onto `DataCenter.model` returned `code: Success` with no error, and DQL read it back verbatim. Reading that node through GraphQL then **degrades, it does not fail** — `data` is still returned with `model: null`, and an entry appears in `errors`: `Error coercing value '"Galleon"' for field 'model' to type DataCenterModel`. A `queryDataCenter` list returned all 10 rows with the error scoped to `path: [queryDataCenter, 9, model]`; the other rows were unaffected. ⚠️ **The trap is a client that reads `data` and ignores `errors` — it sees `model: null` and cannot distinguish "unset" from "corrupt".** Treat an enum as a contract for API callers, not a guarantee about what is in the graph. Valid `@search` indexes for enums are `hash`, `exact`, `regexp` — **`term` and `trigram` are string-only and will be rejected.** Enum values must also be valid GraphQL names (`[_A-Za-z][_0-9A-Za-z]*`): no spaces, hyphens, or leading digits, so a product name like `Cruiser-2` cannot be an enum member without a display-name mapping.
  - **⚠️ `v7` adds `@search` to `ConfigItem.version` — an index apply BLOCKS.** DGraph reindexes the predicate across every ConfigItem before `/admin/schema` returns, and mutations wait behind it. Additive and non-destructive, but schedule it like a migration. **Schema before code**; the wrong order fails visibly and harmlessly — a DGraph on `v6` answers `Field "version" is not defined by type ServerFilter` and the mutation is refused unwritten.
  - **⚠️ `v9` adds `DataCenter.model` (`enum DataCenterModel`).** Additive and non-blocking. Chosen over `String` so consumers (AEP) read the valid set by introspection instead of hardcoding it — the first enum in this schema; `NetworkDevice.role` remains a String with a comment. **Adding a model is a schema change + `VERSION` bump + an apply to every DGraph**, unlike a String where a new value is just data.

**`Server.uHeight` is how many units a server OCCUPIES; `Rack.uHeight` is how
many the rack HAS.** Both nullable — `0` means a rack-mounted device consuming no
unit, which is not "unset". Server height is a MODEL-level fact stored per
instance; promote it to a model entity when a SECOND such fact appears (depth,
power draw, weight), not before.

Values were harvested from NetBox before its decommission; two of thirteen
models resolved only by joining on serviceTag or interface MAC, not by model
string, so the mapping is not reconstructible from orbital alone.

## Schema style *(2026-11-08, pinned by `TestSchemaStyle`)*

- **Every type, interface, enum and field has a `"""` description:** present tense, full stop; allowed values as "One of `a`, `b` or `c`." Descriptions are what GraphiQL and introspection show consumers.
- **Annotations go last, after a blank line.** The parsers are line-based: no prose line may start with `word:` or a lone backticked token, or it reads as an annotation.
- **`#` only in the file header.** Rationale and history go here or in git — the schema ships to every adopter and shows on the Schema page.
- **Prettier runs at 120 columns for `.graphql`** (`.prettierrc.json`). At the default 80 it wraps `@hasInverse` onto its own line, where `InverseEdges` silently loses the pair.

## Schema annotations

The schema carries **two** docstring annotations, and both are about DATA or
IDENTITY. It used to carry thirteen: eleven were view configuration and moved to
`config/views.yaml` (see [UI.md](./UI.md) § Settled Decisions), and `derivesIdFrom:`
was deleted outright — see below.

| Annotation | Scope | Effect |
|---|---|---|
| `jsonString` | field | The String holds a JSON document: the editor parses it into a tree, and a detail page pretty-prints it. Says nothing about placement — that is a view decision. |
| `orbIdSuffix: idrac` | type | The token an owned child's orbId ends with. Default is the lower-cased type name, so only the irregular ones are annotated. |

**Why these two stayed.** DGraph rejects unknown directives, so orbital's
annotations ride description strings — a channel designed for documentation. That
is tolerable for a fact ABOUT THE DATA and was never tolerable for a page
decision: `menuWeight:` was the proof, since a menu position is not a property of
a graph type by any reading and lived there only because the schema was the only
channel available. The split also gives each its own cadence — a schema change is
a version bump, an apply and reindex care; a views change is a file edit picked up
with no schema operation at all.

**`derivesIdFrom:` was REMOVED (2026-10-04), not relocated.** It named the edge a
child's orbId derived from, and the principle it protected still holds — identity
must never be a side effect of a display decision, which is why `orbIdSuffix:` is
still here and not in the views config. What failed was the annotation itself: it
survived on one type, `NetworkInterface`, where it was simply **wrong**. A NIC's
identity comes from its server's serviceTag or its device's serial — the same XOR
that makes its ownership undeclarable from nullability — and the annotation said
`networkAdapter`. Nothing read it, so nothing caught it. The derived-orbId path
uses `<namespace>:<parentName>-<orbIdSuffix>` with the parent the walk arrived
through, which is the parent the child is being created under by construction.

⚠️ **A derived child orbId is a FALLBACK, not an address.** The detail query selects
`orbId` on every subgraph member (`idNameVersionSel`), and `stampFetchedVersions`
overrides each edit target's derived id with the stored one — so a child that
already exists is edited at the id it actually has, however far that is from the
convention (`colo:6CVD664-idrac` and a legacy `colo:server-maintenance-…` both
resolve correctly). Derivation only supplies an id for a child that does **not yet
exist**, which is why changing a `{type}` token never re-keys stored data and needs
no migration. Verified 2026-10-14 against blue, both directions.

⚠️ `debt.md` still carries the Hi-severity orbId-mutability entry: re-keying
orphans every child id, splits the audit trail across two ids, and breaks
cb-controller's SSA list-map identity. Nothing here relaxes that.

**Mechanics — the parts that bite:**

- ⚠️ **GraphQL allows ONE description block per declaration.** Two `"""…"""` in a row is a syntax error DGraph refuses (*"Expected Name, found BlockString"*). Put several annotations on separate lines inside one block; the parsers are line-based.
- **FIELD annotations on an interface are inherited** by implementing types — DGraph forbids redeclaring the field, so the reader inherits instead.
- **An annotation naming a field that does not exist is INERT, never an error.** A page must not fail to render because an annotation went stale.
- **A misspelled annotation is silent** — `"""orbIdSufix: idrac"""` is a valid docstring that derives the wrong orbId for every child of that type. `UnknownAnnotationsIn` reports anything that looks like an annotation and matches none; it logs at boot, so read that line. ⚠️ **The vocabulary shrinking to two makes a typo MORE likely to pass unnoticed, not less** — there is no longer a crowd of near-neighbours to make a misspelling look odd.
- **Annotation-only changes do NOT bump `schema/VERSION`** — but they take effect only once the schema is **applied** to DGraph, which orbital never does on startup.

## ConfigItem interface

- `Namespace` is a pure tenancy boundary — no config fields, never implements `ConfigItem`. Exists solely as an isolation scope for graph partitioning and orphan detection.
- `DataCenter implements ConfigItem` — root node for a data center's subgraph.
- **1:1 between Namespace and DataCenter** — enforced by orbital's application layer, not DGraph. Never allow multiple data centers per namespace or add config fields to `Namespace`.
- The `namespace: Namespace!` field on every `ConfigItem` is a direct reference kept for query performance — always set to the same namespace as the data center. Avoids traversing up through `DataCenter` to reach the namespace boundary.

## orbId convention

`orbId` is `@id(interface: true)` on the `ConfigItem` interface — unique **across every implementing type**, enforced by DGraph as of **schema v8 (2026-09-17)**. A second type reusing an existing orbId is refused: *"already exists for field orbId in some other implementing type of interface ConfigItem"*. Before v8 the directive was a bare `@id`, which DGraph scopes **per implementing type** — a `Rack` and a `Server` could hold the same orbId, and only cross-type *convention* kept them apart. **The directive is NOT retroactive**: altering the schema succeeds even with duplicates already stored, without scanning or rejecting them, so applying it does not prove a graph is clean (verified on v25.3.1). The audit that does is at the end of this section; it passed 2064/2064 with 0 collisions before v8 was applied. **Keep following the prefix convention anyway** — it is what makes an orbId readable and derivable, and the constraint is a backstop, not a substitute. It is **always derivable, never random**: **`<namespace>:<kind>-<natural-key>`**. This makes upserts idempotent (same input → same id) and lets clients construct ids without a lookup. The rule lives in CLAUDE.md Settled Decisions.

### The shape is DECLARED IN THE SCHEMA, not here *(2026-10-06)*

Every ConfigItem type carries **`"""orbIdPattern: …"""`** naming its orbId shape, and that annotation is the source of truth. `{field}` interpolates a scalar, `{edge.field}` crosses a relationship (any depth), `{type}` is the type's identity token — `orbIdSuffix:` when annotated, otherwise the type name lower-cased (`DataCenter` → `datacenter`, `ServerMaintenance` → `servermaintenance`), following Kubernetes, which concatenates (`poddisruptionbudgets`) rather than hyphenating. **Repeat the line to declare alternatives**, for a type whose identity hangs off whichever of several owners it actually has; the first whose placeholders all resolve wins. `orbIdPattern: external` opts a type out.

Two build-time guards in `internal/configitems/schema_consistency_test.go` run in `make test-unit`: every ConfigItem type must declare a pattern, and every pattern must parse and reference fields the schema can resolve. **Adding a type without one fails the build** — there is no default natural key, because there is no safe guess at identity (`Server.name` exists and is not identity), and a wrong one corrupts the graph silently.

This table no longer restates the shapes — it would be a second place to drift. It documents the **choice of natural key**, which is judgement a pattern cannot carry.

| Type | Natural key |
|---|---|
| `DataCenter` | The data centre's own `name` (`colo-galleon`). Prefixed `datacenter-` as of **2026-10-14**, for the same reason `Rack` was the day before: it was a bare `{name}`, which says nothing about what the id names and could collide with any other bare-key type under the interface-level `@id`. ⚠️ Reads long — `colo:datacenter-colo-galleon` repeats the site in both halves — because a namespace holds exactly one data centre and the namespace already identifies it. Kept anyway: one convention that is occasionally verbose beats a per-type exception nobody can predict. ⚠️ **Existing data centres keep their bare ids**; orbIds are immutable, so they migrate when touched. |
| `Rack` | The rack's own `name` — a site label like `A.OF.C.10`, which is what operators call it and what appears on the physical rack. Prefixed `rack-` as of **2026-10-13**: it was a bare `{name}` (CLAUDE.md's "legacy bare key", migrated when next touched), which since schema v8 could COLLIDE with a `DataCenter` of the same name — `orbId` is `@id(interface: true)`, unique across every implementing type, and `DataCenter`'s pattern is also `{name}`. Verified: *"id zzc:mydc already exists for field orbId in some other implementing type of interface ConfigItem"*. ⚠️ **Existing racks keep their bare ids** — `orbId` is immutable, so re-keying means delete-and-recreate plus re-pointing every `Server.rack` and `NetworkDevice.rack`. New racks follow the convention; old ones migrate when touched. |
| `Server` | **The vendor's stable chassis identifier**, stored on `Server.serviceTag`. **Dell:** Redfish `ComputerSystem.SKU` — the Service Tag (`CFRHDX3`). **Supermicro:** Redfish `ComputerSystem.SerialNumber` (`S447008X3823034`), because Supermicro leaves SKU unset *(vendor behaviour — not verified against a live BMC; the Dell half was)*. **NOT Dell's `SerialNumber`** — on 15G that is a different value (R650: SKU `CFRHDX3` vs SerialNumber `MXFC400359006Z`, verified on iDRAC 7.20.10.05); on earlier generations the two coincide (R450: `DLP6K74` for both), which is what made the old "SerialNumber" wording look correct. `Server.serialNumber` holds the raw SerialNumber and is **never** an identity key. This same value is the `<serviceTag>` in the network-* ids below. **Never Redfish `AssetTag`** — org-assigned and often empty (`""` on the R650, null for the A100), which breaks scan-idempotency. |
| `ServerMaintenance` | owner server `serviceTag` — 1:1 with `Server`, so the natural key is just the owner's serviceTag (same value as `server-<serviceTag>`). No discriminator: one maintenance node per server (intent, not history — history lives in the audit log + edge Events). |
| `NetworkDevice` | switch/firewall serial |
| `AzureLocalKubernetesCluster` | the cluster's `name` (`azurelocalkubernetescluster-seapartner01`) |
| `NetworkAdapter` | owner serviceTag + Redfish adapter FQDD |
| `NetworkInterface` (server NIC) | owner serviceTag + Redfish interface FQDD |
| `NetworkInterface` (BMC) | owner serviceTag + Redfish Manager name: `iDRAC` (Dell) / `IPMI` (Supermicro) |
| `NetworkInterface` (device port) | device serial + port (`ge-0/0/0`) |

**Legacy (pre-convention — migrate when next touched, don't treat network types as the special case):** `IPAddress`, `Rack`, `DataCenter`, `KubernetesNode` and the clusters are bare `<ns>:<name>`-shaped; `IdracSettings` and `ServerConfigurationProfile` put the kind token last; `StorageVolume` reaches two hops for its server's serviceTag. (`Server` migrated to `server-<serviceTag>` 2026-08-12.)

Each of those carries an `orbIdPattern:` describing **what is actually stored**, not what the convention wants — verified against the blue dev graph 2026-10-06 and pinned by `TestShippedPatterns_ReproduceStoredOrbIDs`. That is deliberate: a pattern that described the aspiration would report the whole graph as wrong. **The annotation is therefore the migration tracker** — change the pattern, fix the data, and the two agree again.

**The audit — run it before applying the constraint to any graph, and after a bulk import:**

```bash
curl -s localhost:8080/query -H 'Content-Type: application/json' \
  -d '{"query":"{ q(func: has(ConfigItem.orbId)) { ConfigItem.orbId dgraph.type } }"}' \
| python3 -c "
import json,sys,collections
n=json.load(sys.stdin)['data']['q']
by=collections.defaultdict(set)
for x in n:
    by[x['ConfigItem.orbId']].add(tuple(sorted(t for t in x.get('dgraph.type',[]) if t!='ConfigItem')))
dups={k:v for k,v in by.items() if len(v)>1}
print(f'nodes {len(n)}  distinct orbIds {len(by)}  cross-type collisions {len(dups)}')
for k,v in list(dups.items())[:10]: print('  COLLISION', k, v)
"
```

A clean graph reports equal node and orbId counts and zero collisions. **A collision found here cannot be fixed by the constraint** — it is already stored, and it breaks reads today: `getConfigItem` on a duplicated orbId returns *"A list was returned, but GraphQL was expecting just one item"*, and `internal/graphdiff` keys its `Snapshot` by orbId (`graphdiff.go:203`), so one of the two nodes silently disappears from every diff, export preview and change-request base capture.

## A page's subgraph — declared in the views config

- What a page claims is view config (`config/views.yaml`); the edges themselves live in DGraph. Export never reads views.
- A page delete removes its declared paths and clears every survivor's `@hasInverse` edge in the same transaction. Survivors with a broken non-null edge are flagged as orphaned.
- A `/graphql` delete removes only what it names — standard GraphQL, by design. The client owns what it deletes and what it orphans: `deleteServer` leaves its `IdracSettings` with no `server`, and reads selecting that field error. `!` constrains the node that HAS the field, not deletes of the node it points at.

**The structural boundary is unchanged and is not policy-driven:** export is
everything reachable from the Namespace node (DQL `expand(_all_)`), one DataCenter
per namespace. Views never participate.

**Cross-namespace ownership is out of scope — and deliberately not enforced in
code.** Ownership models physical/logical nesting, so a `colo` server cannot
contain an `alaska` disk; Kubernetes forbids the equivalent outright. Nothing in
orbital can produce such an edge: `orbId` is `<namespace>:<kind>-<natural-key>`,
and the editor derives a child's namespace from its parent on create. It would
take a hand-written mutation deliberately pairing orbIds across two namespaces.
Worth knowing if it ever did occur: the failure is silent. Export scopes a data
centre by namespace filter, not by traversal, so a cross-namespace child would be
**excluded from its owner's artifact**, leaving a dangling edge with no error.

> **Why not infer ownership from DGraph automatically?** DGraph encodes
> *relationships*, not *ownership* — `@hasInverse` is bidirectional, there is no
> `@owns`. Projecting the graph to a tree must pick one canonical parent per node
> (a NIC nests under its adapter, not its server *and* device), which is a view
> decision, not a derivable fact.

## Schema graph levels — a drawing rule *(2026-11-08)*

`GET /api/v1/schema/graph` (and the Schema page, which draws it) puts every type on a **level**. This is **a projection for drawing. It makes no ownership claim and does not affect delete scope.** It is built in `configitems.BuildSchemaGraph` from the deployed schema and the views config:

- A type **lives inside** another when it cannot exist without it (a non-null edge back), or when its `orbIdPattern` is built from that edge. It sits one level below the **nearest** such parent, so shortest distance wins. Longest-path pushes KubernetesNode down through its cluster.
- A parent typed by an interface counts as each implementor: ClusterBackup sits under EksaKubernetesCluster. An implementor sits one level below its interface.
- **`canonicalParent:` overrides the choice**, and places a type that lives inside nothing. That is how NetworkInterface sits under NetworkAdapter, and IPAddress under Server.
- Exactly one edge into each type has `setsLevel: true`; every other edge is a cross-link. A layered layout fed cross-links moves types between levels (19 of 21 types mis-ranked in testing), so clients lay out on the `setsLevel` edges only.

The rule reproduces the hand-drawn diagram it replaced. Research and alternatives: `.local/graph-viz-research/`.

## Query patterns

### DQL tilde traversal (reverse edges)
DQL can follow any predicate in reverse using `~`. Used for: finding all nodes in a namespace, finding all items connected to an IP.
```
{ ip(func: eq(IPAddress.address, "10.0.1.15")) {
    uid IPAddress.address
    ~Server.oobIP { uid Server.hostname }
    ~EksaKubernetesCluster.tinkerbellIP { uid EksaKubernetesCluster.clusterType }
    ~KubernetesCluster.controlPlaneEndpoint { uid }
} }
```
Same pattern used for `~ConfigItem.namespace` to find all nodes in a namespace. DQL can traverse any predicate by UID regardless of GraphQL type boundaries. **Use the current concrete-type names from `schema/schema.graphql`** — `EksaConfig` was renamed to `EksaKubernetesCluster` and `controlPlaneIP` to `controlPlaneEndpoint` during the cluster polymorphism refactor; DQL takes the raw predicate string, so a stale name silently returns zero results.

### Reverse-pointer pattern (typed back-refs)
`@hasInverse` requires the back-ref target to **match the level where the forward edge is declared** — interface-level forward edge → interface back-ref; concrete-only forward edge → concrete back-ref. **Exception:** the top-level `ConfigItem` interface itself cannot be a `@hasInverse` target (too generic — DGraph can't reify a single back-edge predicate across every concrete type). For types like `IPAddress` referenced from many directions, the same rule applies per forward edge.

- **Back-ref naming**: `<typeName-camelCase><FieldName-PascalCase>` — e.g. `Server.oobIP` → `IPAddress.serverOobIP`; `EksaKubernetesCluster.tinkerbellIP` → `IPAddress.eksaKubernetesClusterTinkerbellIP`; `KubernetesCluster.backup` → `ClusterBackup.kubernetesClusterBackup` (or `cluster` as a friendly alias when there's no ambiguity, as we did on `ClusterBackup.cluster`). Long but mechanically derived — never invent shorter aliases for the IPAddress hub.
- **Acronyms stay uppercase in names:** `IP`, `MAC`, `IPv4`. *(2026-11-08.)* So `KubernetesNode.ipv4` → `IPAddress.kubernetesNodeIPv4` (it was `…Ipv4` until v20). `IdracSettings` is the exception, because Dell's brand spelling "iDRAC" cannot be written in PascalCase.
- **Cardinality must match reality**: the back-ref field is `T` (singular) when at most one cluster/server/node can legitimately claim a given target, and `[T]` (list) when multiple can. EKS-A workload clusters reuse their management's tinkerbell stack — so `eksaKubernetesClusterTinkerbellIP` is `[EksaKubernetesCluster]`, not singular. Server OOB IPs are 1:1 per server — so `serverOobIP` stays singular. Wrong cardinality silently corrupts data (last-write-wins on the inverse); choose based on the operational relationship, not the schema's syntactic cleanliness.
- **Interface back-refs work when forward edge is interface-level**: `IPAddress.kubernetesClusterControlPlaneEndpoint: KubernetesCluster @hasInverse(field: controlPlaneEndpoint)` works because `controlPlaneEndpoint` is on the `KubernetesCluster` interface. Likewise `ClusterBackup.cluster: KubernetesCluster @hasInverse(field: backup)` works because `backup` is on the interface. Don't fork per concrete type unless the forward edge is concrete-only (like `tinkerbellIP`, which is `EksaKubernetesCluster`-specific).

### Cross-type IP queries
GraphQL cannot traverse typed back-refs polymorphically. For queries like "is this IP already assigned anywhere?" use DQL via `/query` with tilde predicates (see above).

### DGraph update mutation syntax
`update{Type}(input: { filter: ..., set: ... })` — filter and set are wrapped inside `input`, not top-level args.

### A nested child update in a `set` is SILENTLY DISCARDED

**Do NOT try to update an owned child by nesting it inside the parent's `set`.** It looks like it works and it does not. *(Measured 2026-09-16 against DGraph v25.3.1.)*

```graphql
updateServer(input: { filter: { orbId: { eq: "ns:server" } },
                      set: { hostname: "h-NEW",
                             idracSettings: { orbId: "ns:idrac", firmwareVersion: "9.9.9" } } })
```
```
→ numUids: 1, no errors array, HTTP 200
→ hostname                       = "h-NEW"   ✅ parent updated
→ idracSettings.firmwareVersion  = "1.0.0"   ❌ 9.9.9 discarded
```

A nested object in `set` **links by `@id`**; the field values it carries are dropped. There is no error, no warning, and `numUids` counts the parent — so every signal says success. `add{Type}(input: […], upsert: true)` behaves the same way: the parent upserts, the child is untouched.

**Update an existing child with its own `update{Kind}(orbId, set)` mutation.** This is why `configitem-editor.js` dispatches one mutation per affected concrete type rather than one nested mutation — it is a constraint, not a style choice.

**The one nesting that DOES work is a CREATE.** `addServer(input: [{…, idracSettings: {…}}])` creates parent and child together, in one mutation, atomically. So nesting is correct for a new subgraph and wrong for editing an existing one.

### One mutation is one transaction — so N mutations are N transactions, never one

**A single GraphQL mutation IS atomic.** That is not the problem, and reading it as reassurance is the trap. The problem is that *one user action is often several mutations*, and nothing binds them together:

| Scope | One transaction? |
|---|---|
| One mutation field — `updateServer(…)` | **Yes**, atomic |
| N fields in one document — `{ updateServer(…) updateIdracSettings(…) }` | **No** — N transactions |
| N separate HTTP requests | **No** — N transactions |
| N mutation blocks in one **DQL upsert** | **Yes** — one transaction |

So editing a Server and its iDRAC is **two** atomic writes with no relationship: the first can commit while the second fails. Two atomic operations, one half-finished result. Say "a save is several transactions", not "each mutation is a transaction" — the load-bearing word is *several*.

**Do NOT batch mutations into a single GraphQL document expecting all-or-nothing** — batching changes nothing, because the document is not the unit. This is vendor-confirmed, not merely observed — Dgraph maintainer Arijit Das, [Transactions in GraphQL](https://discuss.dgraph.io/t/transactions-in-graphql/6861):

> "Every GraphQL mutation starts a new transaction. A mutation is done via an upsert query, and then a request is sent to Dgraph to commit the transaction." … "if `txn 1` passes but `txn 2` errors out, **Only `txn 2` is rolled back, not `txn 1`.**"

An RFC to add native GraphQL transactions (Jira `GRAPHQL-429`, May 2020) never shipped; a [2021 thread](https://discuss.dgraph.io/t/graphql-transaction-for-entire-mutation/6998) is still asking for it.

```graphql
mutation { addDataCenter(input:$dc){ numUids }   addRack(input:$r){ numUids } }
→ addDataCenter: numUids 1   (PERSISTED)
→ addRack: null + error
```

**Order matters, and it is not "all fields run and some fail".** Root mutation fields execute **serially**. A genuine error aborts the fields AFTER it — Dgraph says so explicitly: *"Mutation second was not executed because of a previous error."* — while any field that already committed **stays committed**. So the damage is every field before the failure, never after it.

**But a compare-and-swap miss is not an error**, so it does not stop anything. That is the case that actually bites, because the response looks clean:

```
updateServer        → numUids: 1   ← committed
updateIdracSettings → numUids: 0   ← compare-and-swap missed
HTTP 200, no errors array
```

Half the write lands, nothing reports a problem, and the later fields ran anyway.

**For a genuinely atomic multi-entity write, use a DQL upsert block.** The whole upsert — the query plus every mutation block in it — commits or rolls back as one transaction. `bulkDeleteGuarded` in `delete.go` is the reference implementation.

⚠️ **Atomicity and conditionality are separate things here, and conflating them is the trap.**

- **Failure** rolls back the entire upsert, across every mutation block.
- **`@if` is evaluated per block.** A false condition skips *that block only* — silently, with `code: Success` and no `errors` array — and the remaining blocks still commit.

So several blocks each carrying their own `@if` ARE still one transaction; what they are not is one *guard*. If the intent is "all these entities or none of them", put them under a **single** condition — otherwise a condition that goes false on one block is a silent partial write, which is the failure mode that actually bites.

**Verification (re-run independently 2026-09-16, dgraph v25.3.1).**

*Structural, and the most durable evidence:* a successful two-block upsert returns **one `start_ts` and one `commit_ts`**, with `preds` spanning predicates from every block — `start_ts: 20435, commit_ts: 20436, preds: [atomtest_name, atomtest_num]`. Both blocks are in one transaction, so Dgraph's snapshot-isolation guarantee gives all-or-nothing.

*Commit-time rollback,* shown with a transaction-conflict abort — the only failure mode that unambiguously happens **after** a write is staged:

```
txn A (2 blocks, no commitNow), block 1 modifies node X  → start_ts 20444, 3 keys, NO commit_ts   (staged)
txn B (commitNow) writes X                               → X = 999, commit_ts 20450
commit txn A                                             → "Transaction has been aborted"
FINAL: X = 999, and block 2's node absent
```

Block 1's write was staged and then discarded at commit. Rollback crosses the block boundary.

⚠️ **Do NOT use a `@unique` violation to test transactional rollback — it cannot.** Verified: a block that DELETES the conflicting value does not clear the way for a later block to insert it; the check reads committed state plus the request's own values and **ignores deletes in the same request**. Its error code is `ErrorInvalidRequest`, the same class as an RDF parse error. So a `@unique` failure is decided **before execution**, and every such test is equally consistent with "rolled back" and "never executed". An earlier version of this section rested on exactly that test and claimed more than it showed.

⚠️ **Dgraph's own documentation does not state multi-block atomicity.** [Upsert](https://docs.dgraph.io/dql/upserts/) says *"The upsert block contains one query block and mutation blocks"* — plural, so the structure is documented — but its only atomicity statement is *"the upsert has to be an atomic operation such that either a new node is created, or an existing node is modified"*, which is the create-or-modify race, not N mutation blocks. `@if` semantics across blocks are undocumented too. Treat all of the above as local measurement and re-verify on a Dgraph upgrade.

### Creating linked nodes — three refusals *(2026-10-27)*

Found copying a cluster's subgraph between namespaces; each cost a failed run.

- **Do NOT reference, by `orbId`, a node created earlier in the SAME add input** — DGraph treats the reference as a second create and refuses (`id … already exists`). Create the target in an earlier mutation, then link to it.
- **An interface-typed edge cannot be set from the child's side, yet a non-null one is required on create** (`KubernetesNode.cluster: KubernetesCluster!` — "unknown field" from the node, "requires a value" without it). Create such children NESTED in the parent's add, which sets the edge. Nested creates are not stamped with `createdBy` (`docs/planning/debt.md`).
- **Never send `in: []`** — an empty list errors (`eq expects atleast 1 argument`) and every later mutation in the request is skipped. Leave the field out instead.

### GraphQL get vs query
`get{Type}(id: ID!)` — reliable for most types. For acronym-named types (e.g. `IPAddress`), prefer `query{Type}(filter: { orbId: { eq: $orbId } })` which is more reliable than `getIPAddress`.

## Comparing two graph snapshots (normalization)

Anything that diffs or fingerprints the graph — the export preview, its `contentHash`, a future published-vs-published diff — must normalize first, because **the same graph reaches you in two different wire shapes**. `internal/graphdiff` owns this; read it before writing any new comparison.

| | Live DQL (`fetchNamespaceSubgraph`) | DGraph native export (`data.json.gz`) |
|---|---|---|
| Shape | one **merged map per node** | a **flat array of per-predicate fragments** |
| `uid` | appears once per node | **recurs** — one fragment per predicate, and one per edge target |
| `dgraph.type` | an **array** | a **string**, one fragment per type |
| Booleans | real JSON `false` | **quoted strings `"false"`** |

Five rules fall out, each of which caused (or would have caused) a real bug:

- **Reassemble the export by `uid` before comparing.** A 663-node export arrives as ~8,000 fragments; fold each fragment's single predicate into the accumulating node (scalars overwrite, edges/types union).
- **Booleans must be coerced.** `"false"` (export) vs `false` (DQL) compares unequal — this produced **174 false-positive "modified" nodes** against real colo data and was invisible to synthetic tests. `canonScalar` normalizes both sides.
- **Compare edges by target `orbId`, never by `uid`.** `dgraph live` reassigns UIDs on restore, so any UID-based comparison reports every edge as changed after a restore.
- **Exclude the churn predicates:** `ConfigItem.version`, `ConfigItem.updatedAt`, `ConfigItem.updatedBy` (rewritten on every write, so a diff would mark every touched node modified) plus DGraph internals `uid` and the tenant `namespace` (`"0x0"` — **not** `ConfigItem.namespace`). `createdAt`/`createdBy` are deliberately KEPT: they only change on delete+recreate, which is real signal.
- **Key everything by `orbId`.** It's the stable identity across instances and restores (see § orbId convention).

**Do NOT fingerprint the exported artifact instead of the normalized graph** — DGraph's native export is **not byte-deterministic** (the same finding that killed checksum-based backup dedup). Hash the canonical model; it's stable by construction.

The one guard that proves normalization is correct is a **round-trip**: export a DC, then diff the current graph against that same artifact — the result must be empty. Any normalizer disagreement shows up immediately.

## Blue-green DGraph topology

- **Blue:** live, serves Topology API and all client queries. Never expose to external clients directly.
- **Scratch (green):** idle-warm, used exclusively for export and validation. Never exposed to external clients.
- One shared blue instance serves all data centers. `DataCenter` is the root partitioning node. Do not design for multi-instance blue topology.
- **Scratch wiped at START of each export** (`drop_all`) — prevents stale data from prior exports bleeding in. A wipe-at-end-only approach caused stale data in subsequent exports.
- **Export jobs globally serialized** — scratch is shared state; only one may be pending/running at a time across all data centers. Returns 409 if another is in progress.
- **Per-job scratch export directories** — each job writes to `/dgraph/export/<jobID>/` inside scratch container (host-side: `DGRAPH_SCRATCH_EXPORT_DIR/<jobID>/`). Container-side base path `/dgraph/export` is hardcoded; only host-side mount path is configurable. Directory persists until user deletes the job — never auto-cleaned.
- **DGraph export `destination` parameter** — routes output to a specific path. DGraph writes a timestamped subdirectory (`dgraph.r<raft>.u<date>.<time>/`) inside the destination.
- **`ORBITAL_EXPORT_DIR` must be PVC-backed in AKS** — default `./subgraph-exports` is ephemeral, lost on pod restart. Set to `/scratch-exports/zips` in `deploy/base/deploy.yaml`.
- **Helm chart `backups.full.enabled` gates PVC mount on scratch DGraph** — set to `true` with never-firing cron (`"0 0 31 2 *"`) to keep PVC mounted without running backup jobs. Setting to `false` silently removes the PVC and export fails.

## Seeding

- `orbId` format convention: `"<namespace>:<entity-name>"` — e.g. `"alaska-dot:alaska-dot-galleon"`, `"alaska-dot:Rack-1"`
- Cross-type references must use `orbId`, not `name` — `orbId` is the `@id` field. Using `{ name: "..." }` fails with "field orbId cannot be empty".
- `addNamespace` takes a single object (not array): `addNamespace(input: { name: "..." }, upsert: true)`
- All ConfigItem nodes require `orbId`, `name`, `namespace`, `createdBy`, `createdAt`
- Order: `addNamespace` → `addDataCenter` → `addRack` → `addServer` in a single mutation batch
- DGraph upsert never deletes stale nodes — add explicit `deleteX` mutations in `seed-dgraph.sh` for removed nodes
- `hostname` and `rackPosition` on `Server` are **design intent** fields (admin-set, not orb scan). Convention: `r{rack:02d}-u{position:02d}.{datacenter}` — e.g. `r01-u17.alaska-dot-cruiser`
- `make seed-aks` is additive; `make seed-aks CLEAN=1` drops all data first (clean slate). Both also seed the Postgres admin user.
- **Full seed produces 1,351 config items** — 9 DC + 24 Rack + 188 Server + 155 IdracSettings + 106 StorageController + 313 StorageVolume + 368 StorageDevice + 188 IPAddress

## Redfish / hardware naming

- Redfish model convention: `PowerEdge R650`, `PowerEdge XE9680` — no "Dell" prefix in the model field. Manufacturer (`Dell`) stored as a separate field.
- Display-side field ordering rule (Server, IdracSettings, and any new detail view) is in `docs/reference/UI.md` under "Field-value row ordering": hierarchy → identity → alphabetical. Schema declaration order is NOT a display contract.
