// configitem-editor.js — generic edit-modal submit handler for any parent
// ConfigItem page (Server / DataCenter / KubernetesCluster). Mirrors the
// Go-side `internal/configitems` registry: the page handler hands this module
// a `targets` array describing every editable entity in the JSON editor tree
// (the parent itself + each subgraph member), and this module:
//
//   1. Snapshots each target's subtree at modal open.
//   2. On submit, diffs each target against its snapshot.
//   3. Pre-flights every target's current version, then dispatches one
//      canonical update{Kind} mutation per changed target (or add{Kind} for
//      first-time creates), SEQUENTIALLY and fail-fast.
//   4. Reloads the parent fragment via the shared helper.
//
// This comment said PARALLEL until 2026-09-23, five sessions after the dispatch
// was made sequential (2026-09-16) precisely so a mid-sequence failure stops
// rather than committing the rest. See docs/reference/UI.md.
//
// Why generic
//
// Every silent bug from the cluster-backup feature (this session) had a
// per-page reimplementation as its root cause: wrong reload-target id,
// missing snapshot diff, composite-mutation bypassing the audit diff
// renderer, `addX.upsert` for edits instead of `update{Kind}`, custom
// variable names breaking the audit resource extractor. Centralizing the
// logic kills the entire bug class for any page that adopts this module.
//
// What the target shape looks like
//
//   {
//     // JSON path into the editor's tree. [] = the root entity. ["backup","etcd"] = nested.
//     path: string[],
//     // The ConfigItem type name (matches internal/configitems registry).
//     kind: string,
//     // This entity's orbId. Used as $orbId in update mutations.
//     orbId: string,
//     // Scalar fields the editor exposes. Used to build the `set` map.
//     fields: string[],
//     // GraphQL response selection field name on Add{Kind}Payload — used so
//     // the audit extractor finds the orbId in the response body.
//     payloadField: string,
//     // Optional: only present for subgraph members. The @hasInverse field on
//     // THIS type that points back to the parent (e.g. EtcdBackup.clusterBackupEtcd).
//     parentInverseField?: string,
//     // Optional: parent entity's orbId — used when linking a new child to
//     // its parent on first-time create.
//     parentOrbId?: string,
//     // Optional: when adding a new child whose parent ConfigItem might not
//     // exist yet, this declares the parent's metadata so we can create it.
//     parentWrapper?: { kind: string, orbId: string, name: string },
//   }
//
// The page handler builds this list from the Go-side registry — see
// internal/handler/cluster.go for the reference implementation.

import { BASE, safeDomId, subgraphOrbIds, apiErrorFromBody, apiErrorText, gqlErrorMessage } from './shared.js'

// getByPath walks `obj` following `path` (an array of keys) and returns the
// value at that location, or undefined if any intermediate key is missing.
function getByPath(obj, path) {
  let cur = obj
  for (const key of path) {
    if (cur == null || typeof cur !== 'object') return undefined
    cur = cur[key]
  }
  return cur
}

// subtreeFor returns the slice of the tree one TARGET owns.
//
// A single-cardinality member is the object at its path. A LIST member's path
// resolves to the whole array, which every one of that list's targets shares —
// so the element is picked by `orbId`, never by position. Position would send a
// value to whichever row happened to sort there, and the editor lets a reader
// reorder an array freely.
//
// Returns undefined when the row is gone from the array. That reads as "no
// change" rather than "delete": membership is not editable here, and a removal
// has to go through delete, where the preview names what it would orphan.
function subtreeFor(obj, t) {
  const at = getByPath(obj, t.path)
  if (!Array.isArray(at)) return at
  return at.find(e => e && typeof e === 'object' && e.orbId === t.orbId)
}

// rootWithoutSubtrees returns a shallow copy of `state` with the top-level
// keys consumed by any target path removed. Used to compute the root
// entity's diff (everything that isn't a nested editable child).
function rootWithoutSubtrees(state, targets) {
  if (state == null || typeof state !== 'object') return {}
  const out = { ...state }
  for (const t of targets) {
    if (t.path.length > 0) {
      delete out[t.path[0]]
    }
  }
  return out
}

// buildUpdateCall constructs the canonical
// `update{Kind}(input: { filter: { orbId: { eq: $orbId } }, set: $set })`
// mutation. This shape triggers orbital's generic before-fetch + diff renderer.
// Do NOT change to add{Kind}.upsert — that path skips the before-fetch and
// shows raw variables instead of a colored diff. See docs/reference/AUDIT.md.
function buildUpdateCall({ kind, orbId, set, remove, payloadField, version }) {
  // `remove` clears fields the user emptied. DGraph ignores null in `set` and
  // rejects "" on typed scalars (DateTime), so clearing requires `remove` with
  // the field's prior value. Only declare/send it when non-empty so existing
  // set-only edits are byte-for-byte unchanged.
  const hasRemove = remove && Object.keys(remove).length > 0

  // version is orbital's OCC check: the proxy compares it to the entity's
  // CURRENT version and returns 409 if someone else wrote in between. It is
  // stripped before the body reaches DGraph — a variable orbital consumes, not
  // one DGraph ever sees — so it is NOT declared in the query, only sent.
  //
  // This was lost in b1157ac (2026-06-20) when the per-page edit modals were
  // replaced by this module: each of them passed version, and the shared
  // module never carried it forward. MVCC was off on every UI edit for two and
  // a half months, and nothing failed — version is opt-in server-side, so an
  // absent client is indistinguishable from one that declined to use it.
  //
  // Zero/undefined means the page did not know the version (a first-time
  // create has none). Omit rather than send 0, which would never match and
  // would refuse every edit.
  const guarded = Number.isInteger(version) && version > 0
  const variables = hasRemove ? { orbId, set, remove } : { orbId, set }
  if (guarded) variables.version = version

  return {
    query: `mutation Update${kind}($orbId: String!, $set: ${kind}Patch!${hasRemove ? `, $remove: ${kind}Patch` : ''}) {
      update${kind}(input: { filter: { orbId: { eq: $orbId } }, set: $set${hasRemove ? ', remove: $remove' : ''} }) { ${payloadField} { orbId } }
    }`,
    variables,
  }
}

// buildAddCall constructs a first-time-create mutation. Response selection
// includes the payload field with orbId so the audit extractor links the new
// resource. No diff is rendered (no before-state); audit shows raw variables.
function buildAddCall({ kind, input, payloadField }) {
  return {
    query: `mutation Add${kind}($input: [Add${kind}Input!]!) {
      add${kind}(input: $input, upsert: true) { numUids ${payloadField} { orbId } }
    }`,
    variables: { input: [input] },
  }
}


// relationEdits returns only the edge selects that CHANGED. An edge is set with
// a reference and cleared with `remove` carrying its current value — `set: null`
// is a no-op, the same asymmetry scalars have.
function relationEdits(modal) {
  const set = {}
  const remove = {}
  if (!modal) return { set, remove }
  for (const el of modal.querySelectorAll('[data-edit-rel]')) {
    const field = el.dataset.editRel
    const current = el.dataset.editRelCurrent || ''
    const chosen = el.value || ''
    if (chosen === current) continue
    if (chosen === '') remove[field] = { orbId: current }
    else set[field] = { orbId: chosen }
  }
  return { set, remove }
}

// rowTarget is a list row's save target. A row whose only editable part is a
// link has no entry in the JSON tree's targets, so it is described from its own
// markup instead of being skipped.
function rowTarget(modal, targets, orbId) {
  const t = targets.find(x => x.orbId === orbId)
  if (t) return t
  const row = [...modal.querySelectorAll('[data-edit-member-row]')].find(r => r.dataset.rowOrbId === orbId)
  if (!row || !row.dataset.rowPayloadField) return null
  return { kind: row.dataset.rowKind, orbId, payloadField: row.dataset.rowPayloadField, version: Number(row.dataset.rowVersion) || 0 }
}

// rowRelationEdits returns each list row's changed reference selects, keyed by
// the row's orbId, as the set/remove of that row's own update.
function rowRelationEdits(modal) {
  const out = {}
  if (!modal) return out
  for (const el of modal.querySelectorAll('[data-edit-row-rel]')) {
    const field = el.dataset.editRowRel
    const current = el.dataset.editRelCurrent || ''
    const chosen = el.value || ''
    if (chosen === current) continue
    const e = out[el.dataset.rowOrbId] || (out[el.dataset.rowOrbId] = { set: {}, remove: {} })
    if (chosen === '') e.remove[field] = { orbId: current }
    else e.set[field] = { orbId: chosen }
  }
  return out
}

// createInputValue reads a create-form input as the GraphQL type it declares.
// undefined for an empty input, which the caller leaves out of the mutation.
export function createInputValue(el) {
  const raw = (el.value || '').trim()
  if (raw === '') return undefined
  switch (el.dataset.createType) {
    case 'Boolean': return raw === 'true'
    case 'Int': case 'Int64': return parseInt(raw, 10)
    case 'Float': return parseFloat(raw)
    case 'DateTime': {
      // DGraph wants RFC3339. Accept whatever Date can parse and normalise
      // it; hand back the raw text when it cannot, so the server reports a
      // bad value rather than this silently inventing one.
      const d = new Date(raw)
      return isNaN(d.getTime()) ? raw : d.toISOString()
    }
    default: return raw
  }
}

// scopeSelectTo limits a select of existing nodes to one namespace, disabled
// until there is one. A choice made for another namespace is cleared.
export function scopeSelectTo(sel, ns) {
  sel.value = ''
  sel.disabled = !ns
  for (const opt of sel.options) {
    if (!opt.value) continue
    const other = opt.dataset.namespace !== ns
    opt.hidden = other
    opt.disabled = other
  }
}

// orbIdsInUse returns which of the given orbIds already exist.
export async function orbIdsInUse(ids) {
  const wanted = ids.filter(Boolean)
  if (!wanted.length) return []
  const r = await fetch(BASE + '/graphql', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      query: 'query InUse($ids: [String!]) { queryConfigItem(filter: { orbId: { in: $ids } }) { orbId } }',
      variables: { ids: wanted },
    }),
  })
  const body = await r.json()
  return ((body.data && body.data.queryConfigItem) || []).map(n => n.orbId)
}

// newRowOrbId fills a new row's orbId template from the row's own inputs, or
// '' while one it needs is empty. The parent's placeholders arrive filled.
function newRowOrbId(row, ns) {
  let out = row.dataset.rowOrbidTemplate || ''
  let blank = false
  for (const el of row.querySelectorAll('[data-create-row-field]')) {
    const token = `{${el.dataset.createRowField}}`
    if (!out.includes(token)) continue
    const v = (el.value || '').trim()
    if (v === '') blank = true
    out = out.replaceAll(token, v)
  }
  return (blank || out === '' || out.includes('{')) ? '' : `${ns}:${out}`
}

// wireMemberLists connects the modal's row controls: Add clones the page's row
// template, and ticking Delete loads the same preview the page's Delete shows.
function wireMemberLists(modal, ns) {
  if (!modal || !modal.querySelector('[data-edit-member-list]')) return
  const refreshIds = () => {
    for (const row of modal.querySelectorAll('[data-edit-new-row]')) {
      const out = row.querySelector('[data-edit-new-row-orbid]')
      if (out) out.textContent = newRowOrbId(row, ns) || '—'
    }
  }
  modal.addEventListener('click', (e) => {
    const add = e.target.closest('[data-edit-add-row]')
    if (add) {
      e.preventDefault()
      const field = add.dataset.editAddRow
      const tpl = [...document.querySelectorAll('template[data-edit-add-row-template]')]
        .find(t => t.dataset.editAddRowTemplate === field && t.dataset.editFor === modal.dataset.orbId)
      const host = modal.querySelector(`[data-edit-new-rows="${field}"]`)
      if (!tpl || !host) return
      // Newest first, next to the Add button that made it.
      host.prepend(tpl.content.cloneNode(true))
      const row = host.firstElementChild
      for (const sel of row.querySelectorAll('[data-create-scoped]')) scopeSelectTo(sel, ns)
      refreshIds()
      row.scrollIntoView({ block: 'nearest', behavior: 'smooth' })
      const first = row.querySelector('[required]') || row.querySelector('input, select')
      if (first) first.focus({ preventScroll: true })
      return
    }
    const drop = e.target.closest('[data-edit-drop-new-row]')
    if (drop) {
      e.preventDefault()
      drop.closest('[data-edit-new-row]').remove()
    }
  })
  modal.addEventListener('input', (e) => {
    if (e.target.closest('[data-edit-new-row]')) refreshIds()
  })
  modal.addEventListener('change', async (e) => {
    const box = e.target.closest('[data-edit-delete-row]')
    if (!box) return
    const row = box.closest('[data-edit-member-row]')
    const slot = row.querySelector('[data-edit-delete-preview]')
    const seq = String(Number(row.dataset.previewSeq || 0) + 1)
    row.dataset.previewSeq = seq
    delete row.dataset.previewLoaded
    for (const sel of row.querySelectorAll('[data-edit-row-rel]')) sel.disabled = box.checked
    if (!box.checked) {
      slot.innerHTML = ''
      slot.style.display = 'none'
      return
    }
    slot.textContent = 'Loading what this deletes…'
    slot.style.display = ''
    const list = row.closest('[data-edit-member-list]')
    let text
    try {
      const r = await fetch(BASE + list.dataset.previewUrl + '?member=' + encodeURIComponent(row.dataset.rowOrbId))
      text = r.ok ? await r.text() : null
      if (row.dataset.previewSeq !== seq) return // re-toggled while loading
      if (text === null) {
        slot.textContent = await apiErrorText(r, 'Could not load what this deletes')
        return
      }
    } catch (_) {
      if (row.dataset.previewSeq === seq) slot.textContent = 'Could not load what this deletes.'
      return
    }
    slot.innerHTML = text
    // The page's own Delete looks its version up by this id.
    slot.querySelector('#cfg-delete-version')?.remove()
    row.dataset.previewLoaded = 'true'
  })
}

// memberEdits reads the rows added and the rows ticked for delete. A delete is
// only sent once its preview has been shown.
function memberEdits(modal, ns) {
  const adds = {}
  const addIds = []
  const deletes = []
  if (!modal) return { adds, addIds, deletes }
  for (const row of modal.querySelectorAll('[data-edit-new-row]')) {
    const field = row.dataset.editNewRow
    const orbId = newRowOrbId(row, ns)
    if (!orbId) return { error: `Fill the fields each new ${field} row needs — its Orb ID is built from them.` }
    if (addIds.includes(orbId)) return { error: `Two new ${field} rows would get the same Orb ID (${orbId}). Give them different values.` }
    addIds.push(orbId)
    const entry = { orbId, namespace: ns }
    for (const el of row.querySelectorAll('[data-create-row-field]')) {
      const v = createInputValue(el)
      if (v !== undefined) entry[el.dataset.createRowField] = v
    }
    for (const sel of row.querySelectorAll('[data-create-row-rel]')) {
      if (sel.value) entry[sel.dataset.createRowRel] = { orbId: sel.value }
      else if (sel.required) return { error: `Each new ${field} row needs a ${sel.dataset.createRowRel}.` }
    }
    ;(adds[field] || (adds[field] = [])).push(entry)
  }
  for (const box of modal.querySelectorAll('[data-edit-delete-row]:checked')) {
    const row = box.closest('[data-edit-member-row]')
    if (row.dataset.previewLoaded !== 'true') {
      return { error: `Nothing was saved: what deleting ${row.dataset.rowOrbId} removes has not been shown. Untick Delete and tick it again.` }
    }
    deletes.push({ orbId: row.dataset.rowOrbId, kind: row.dataset.rowKind, version: parseInt(row.dataset.rowVersion, 10) })
  }
  return { adds, addIds, deletes }
}

// valueForMutation stringifies fields declared String in the schema whose VALUE
// is JSON (DataCenter.assetDataV2). Sending them as structure is rejected —
// "cannot use as String" from DGraph on the mutation path, and by the changeset
// validator on the proposal path, which checks it before a reviewer ever sees it.
function valueForMutation(t, f, v) {
  const jsonStrFields = new Set(t.jsonStringFields || [])
  if (!jsonStrFields.has(f)) return v
  return typeof v === 'string' ? v : JSON.stringify(v)
}

// An "empty" value the user cleared: null, "", or a deleted key. These must
// never go into `set` (DGraph ignores null and rejects "" on DateTime) —
// clearing is expressed via `remove`/`clear` instead.
function isEmpty(v) { return v === undefined || v === null || v === '' }

// scalarPayload and removePayload were closures inside onSubmit until the
// change-request path needed the same two computations. Both are pure — they
// capture nothing — so they are hoisted rather than copied: a second copy would
// drift the first time someone changes what counts as empty, and the two paths
// would then propose something different from what they would have written.

function scalarPayload(t, sub) {
  const out = {}
  for (const f of t.fields) if (f in sub && !isEmpty(sub[f])) out[f] = valueForMutation(t, f, sub[f])
  return out
}

// removePayload builds the `remove` map: fields that HAD a value in the snapshot
// and are now empty in the edited state. DGraph clears a scalar only via
// `remove` (with its prior value), never via set:null/set:"". Type-agnostic —
// DateTime, String, etc. all clear the same way.
function removePayload(t, before, sub) {
  const out = {}
  if (before == null) return out
  for (const f of t.fields) {
    if (!isEmpty(before[f]) && isEmpty(sub == null ? undefined : sub[f])) {
      out[f] = valueForMutation(t, f, before[f])
    }
  }
  return out
}

// unknownKeys returns scalar keys the user typed that the type does not declare
// as editable.
//
// These used to be DROPPED in silence: scalarPayload iterated t.fields, so a
// typo'd key produced a success toast, a version bump and an audit row with the
// value discarded — a typo was indistinguishable from a real edit (debt.md, Hi;
// hit live 2026-09-22 with serialNumber).
//
// Refusing here is only correct BECAUSE t.fields is now derived from the
// deployed schema. While it was the hand-maintained FormFields list, refusing
// would have blocked real schema fields that the list simply had not caught up
// with — which is the same bug pointing the other way, and is why an earlier
// attempt at this was reverted.
//
// Structure is skipped, not reported: nested objects and arrays are subgraph-member
// subtrees and edges, which the caller handles separately. Stamped fields are
// orbital's to write and never the user's.
function unknownKeys(t, sub) {
  if (!sub) return []
  const declared = new Set(t.fields || [])
  const out = []
  for (const [k, v] of Object.entries(sub)) {
    // `orbId` is how a list entry says WHICH member it is, not a field to
    // write. It is in the tree deliberately (see the renderer) and must not be
    // read as a typo, nor sent in `set` — identity is not editable.
    if (declared.has(k) || STAMPED_FIELDS.has(k) || k === 'orbId') continue
    if (v !== null && typeof v === 'object') continue
    out.push(k)
  }
  return out
}

// STAMPED_FIELDS are written by orbital, never proposed by a client. The
// changeset validator rejects them outright — `version` is the MVCC counter and
// created*/updated* are provenance, so accepting them from a proposal would let
// a change request rewrite the very trail the approval depends on.
const STAMPED_FIELDS = new Set([
  'id', 'orbId', 'namespace', 'version', 'createdAt', 'createdBy', 'updatedAt', 'updatedBy',
])

function withoutStamped(obj) {
  const out = {}
  for (const [k, v] of Object.entries(obj || {})) {
    if (!STAMPED_FIELDS.has(k)) out[k] = v
  }
  return out
}

// buildChangeset renders the same edit the mutation path renders, in the
// store-neutral form the change-request API takes.
//
// It is NOT a translation of the `calls` array, and cannot be: the mutation
// path FOLDS a brand-new child subtree into its parent's `set` as a nested
// object, and DGraph link semantics make that legal there. A changeset forbids
// it — an edge value may carry only a reference, because DGraph links on an
// edge rather than writing through it, so a nested payload would be accepted
// and silently discarded. This flattens the fold instead: one item per entity,
// wrapper before the children that reference it, which the API permits because
// merge applies items in order.
//
// Exported for test: the fold-flattening is the part with no visual tell, so it
// is asserted directly rather than inferred from a screenshot.
// changedOnly drops fields whose value is what it already was.
//
// The mutation path sends an entity's WHOLE scalar payload on every update —
// harmless for DGraph, since writing a field its current value is a no-op. A
// changeset is not a mutation: it is a record of what someone proposed, it is
// read by a reviewer, and merging it WRITES every field it names. Carrying six
// fields for a one-field edit made the request claim authority over five the
// author never touched, and made every count derived from it read six.
//
// Compared against the SNAPSHOT taken when the modal opened — not against
// current intent. Only the editor knows which fields this person actually
// touched; the server can only ask "does this differ from intent now?", which
// is a different question with a worse answer: if a colleague edited a field
// while this modal was open, comparing against current intent would KEEP the
// stale value here and silently revert their write on merge.
function changedOnly(next, prev) {
  const out = {}
  for (const k of Object.keys(next || {})) {
    if (JSON.stringify(next[k]) !== JSON.stringify((prev || {})[k])) out[k] = next[k]
  }
  return out
}

// guardVersion is the entity-level precondition for a changeset item: the
// `version` this page was rendered from.
//
// Same token, same meaning, as the `version` a direct save sends — that is
// the point. A client should not meet two concurrency concepts depending on
// whether it saves or proposes.
//
// Returns undefined when the page has no version for the target, and the item
// is then unconditional at entity level. Two cases, both legitimate: a
// first-time CREATE has no version to match (orbital refuses a supplied one at
// validation, so sending 0 would break every create), and StorageDevice /
// NetworkInterface targets still carry no version because BuildEditTargets
// derives their orbIds from the legacy convention — the `leafSuffix` item in
// debt.md. Those edits stay unguarded on this path exactly as they do on the
// direct-save path; fix it there and the version arrives for both at once.
function guardVersion(target) {
  const v = target && target.version
  return Number.isInteger(v) && v > 0 ? v : undefined
}

// staleTargets reads the CURRENT version of every entity this save will update
// and returns the labels of those that moved since the modal opened. [] when
// nothing moved, null when the check itself could not run.
//
// One aliased query, not one per entity: N round trips here would reintroduce
// the window this exists to close. query{Kind} rather than get{Kind} — the
// getter is unreliable for acronym-named types (docs/reference/DGRAPH.md).
//
// Creates are skipped: there is no prior version to be stale against. Targets
// carrying no version are skipped too — they are unguarded by construction, and
// silently inventing a check for them here would be worse than the honest gap.
async function staleTargets(changes, rootWrites, rootTarget, rootOrbId, extra = []) {
  const want = []
  if (rootWrites && rootTarget && Number.isInteger(rootTarget.version) && rootTarget.version > 0) {
    want.push({ orbId: rootOrbId, kind: rootTarget.kind, version: rootTarget.version })
  }
  for (const ch of changes) {
    const t = ch.target
    if (t.path.length === 0 || !ch.existed) continue
    if (!Number.isInteger(t.version) || t.version <= 0) continue
    want.push({ orbId: t.orbId, kind: t.kind, version: t.version })
  }
  for (const e of extra) {
    if (Number.isInteger(e.version) && e.version > 0) want.push(e)
  }
  if (want.length === 0) return []

  const query = 'query PreflightVersions {\n' + want.map((w, i) =>
    `  a${i}: query${w.kind}(filter: {orbId: {eq: ${JSON.stringify(w.orbId)}}}) { orbId version }`
  ).join('\n') + '\n}'

  let body
  try {
    const r = await fetch(BASE + '/graphql', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ query }),
    })
    if (!r.ok) return null
    body = await r.json()
  } catch (_) {
    return null
  }
  // A GraphQL-level error means the check did not run. Refusing to save is the
  // safe answer: proceeding would be exactly the unchecked write this prevents.
  if (gqlErrorMessage(body)) return null
  const data = (body && body.data) || {}

  const moved = []
  want.forEach((w, i) => {
    const rows = data['a' + i]
    const node = Array.isArray(rows) ? rows[0] : rows
    if (!node) { moved.push(shortLabel(w)); return }          // vanished since the modal opened
    if (node.version !== w.version) moved.push(shortLabel(w))
  })
  return moved
}

// matchedNothing reports whether a mutation response wrote nothing: numUids 0,
// or an empty payload array. The editor selects the payload (`{ x { orbId } }`)
// and merge selects numUids, so both shapes have to be read — the same two the
// server's casMissed handles.
function matchedNothing(body) {
  const data = body && body.data
  if (!data || typeof data !== 'object') return false
  for (const v of Object.values(data)) {
    if (!v || typeof v !== 'object') continue
    if (typeof v.numUids === 'number') return v.numUids === 0
    for (const inner of Object.values(v)) {
      if (Array.isArray(inner)) return inner.length === 0
    }
  }
  return false
}

function shortLabel(t) {
  const id = t.orbId || ''
  const short = id.includes(':') ? id.slice(id.indexOf(':') + 1) : id
  return t.kind ? `${t.kind} ${short}` : short
}

// partialMsg names what DID land. "Conflict — please reload" while two thirds
// of the edit is committed is worse than the partial write itself: it makes the
// operator's next decision wrong.
function partialMsg(applied, reason) {
  if (!applied.length) return `Nothing was saved — ${reason}.`
  return `${reason}. SAVED: ${applied.join(', ')}. The rest was not saved — reload before editing again.`
}

export function buildChangeset({
  namespace, rootTarget, rootOrbId, rootScalars, rootBefore, rootRemove,
  changes, wrappersNeeded, foldedOrbIds,
}) {
  const items = []

  // 1. Wrappers first — nothing may reference an entity that does not exist yet.
  for (const w of wrappersNeeded.values()) {
    items.push({
      orbId: w.orbId,
      type: w.kind,
      op: 'upsert',
      set: withoutStamped({ name: w.name }),
    })
  }

  // 2. Children that the mutation path would have folded into the wrapper.
  //    Each becomes its own item, pointing back at its wrapper by reference.
  for (const ch of changes) {
    const t = ch.target
    if (!foldedOrbIds.has(t.orbId)) continue
    const set = withoutStamped({ name: deriveName(t), ...scalarPayload(t, ch.currentSub || {}) })
    if (t.parentInverseField && t.parentOrbId) {
      set[t.parentInverseField] = { orbId: t.parentOrbId }
    }
    items.push({ orbId: t.orbId, type: t.kind, op: 'upsert', set })
  }

  // 3. The root's own scalar edits, plus a REFERENCE to any wrapper just
  //    created — a reference, never the nested object the mutation path uses.
  // Narrowed before the wrapper references go in: a new wrapper is a real
  // change and has no prior value to compare against.
  const rootSet = changedOnly(
    withoutStamped(rootScalars || {}),
    rootTarget && rootBefore ? withoutStamped(scalarPayload(rootTarget, rootBefore)) : {},
  )
  for (const w of wrappersNeeded.values()) {
    rootSet[w.parentField] = { orbId: w.orbId }
  }
  const rootClear = Object.keys(rootRemove || {}).filter(f => !STAMPED_FIELDS.has(f))
  if (Object.keys(rootSet).length > 0 || rootClear.length > 0) {
    const rootItem = {
      orbId: rootOrbId,
      type: rootTarget ? rootTarget.kind : undefined,
      op: 'update',
      set: rootSet,
      clear: rootClear,
    }
    const rootVersion = guardVersion(rootTarget)
    if (rootVersion !== undefined) rootItem.version = rootVersion
    items.push(rootItem)
  }

  // 4. Everything else — edits to existing children, and creates under a
  //    wrapper that already exists.
  for (const ch of changes) {
    const t = ch.target
    if (t.path.length === 0) continue        // root handled above
    if (foldedOrbIds.has(t.orbId)) continue  // folded child handled above
    const sub = ch.currentSub || {}
    if (ch.existed) {
      // `existed` is the branch that matters: a create legitimately needs every
      // field, so only updates are narrowed.
      const set = changedOnly(
        withoutStamped(scalarPayload(t, sub)),
        withoutStamped(scalarPayload(t, ch.before || {})),
      )
      // `remove` carries the field's PRIOR VALUE because DGraph needs it to
      // clear; the store-neutral form needs only the name. Lossless: merge
      // re-reads the current value when it builds the mutation, and if that
      // value moved, the request is stale and will not merge — so the prior
      // value can never be needed and wrong at the same time.
      const clear = Object.keys(removePayload(t, ch.before, sub)).filter(f => !STAMPED_FIELDS.has(f))
      if (Object.keys(set).length === 0 && clear.length === 0) continue
      const childItem = {
        orbId: t.orbId, type: t.kind, op: 'update', set, clear,
      }
      // Only on the `existed` branch. The create branch below deliberately gets
      // none — there is no version to match, and orbital refuses a supplied one.
      const childVersion = guardVersion(t)
      if (childVersion !== undefined) childItem.version = childVersion
      items.push(childItem)
    } else {
      const set = withoutStamped({ name: deriveName(t), ...scalarPayload(t, sub) })
      if (t.parentInverseField && t.parentOrbId) {
        set[t.parentInverseField] = { orbId: t.parentOrbId }
      }
      items.push({ orbId: t.orbId, type: t.kind, op: 'upsert', set })
    }
  }

  return { namespace, changes: items }
}

// activeChangeRequestsFor answers "what is in flight for this item?" for a whole
// ConfigItem subtree — the entity plus its declared subgraph.
//
// `active` is open PLUS approved-not-yet-merged: `status=open` would miss the
// approved ones, because approved is derived rather than stored.
//
// ONE request, not a chunked set. The API's orbId cap sits above the largest
// real subtree, so the list always fits; if it ever stops fitting the API
// refuses outright rather than truncating, which is a visible failure instead
// of a quietly narrowed answer. This deliberately does NOT split-and-merge:
// chunks overlap in their results — a request naming both a server and its
// iDRAC comes back in two of them — so every consumer would need an
// overlap-aware union by id, and that is the API's job to make unnecessary.
//
// Best-effort by design: an unreachable endpoint leaves the caller with an
// empty answer rather than an error, because no notice is better than blocking
// an edit on a badge.
export function activeChangeRequestsFor(orbIds) {
  const ids = [...new Set((orbIds || []).filter(Boolean))]
  if (ids.length === 0) return Promise.resolve({ total: 0, items: [] })

  const qs = ids.map(id => 'orbId=' + encodeURIComponent(id)).join('&')
  return fetch(BASE + '/api/v1/change-requests?status=active&' + qs, { headers: { Accept: 'application/json' } })
    .then(r => (r.ok ? r.json() : null))
    .then(j => ({ total: (j && j.total) || 0, items: (j && j.items) || [] }))
    .catch(() => ({ total: 0, items: [] }))
}

// applyGateState resolves how this edit will be written and tells the user
// BEFORE they spend effort on it.
//
// Two things are surfaced, and both are about not wasting someone's work:
//   - the Save button says what it will actually do, so a gated user does not
//     type an edit expecting it to land and then meet a refusal;
//   - a change already in flight on this entity is flagged, so two people do not
//     unknowingly propose conflicting edits to the same thing.
//
// Both reads are best-effort. If either call fails the editor stays exactly as
// it was — an unreachable policy endpoint must not stop someone editing.
function applyGateState({ modal, submitBtnId, reloadOrbId, rootKind, targets, namespaceOf, setMode, proposeNow }) {
  const btn = submitBtnId ? document.getElementById(submitBtnId) : null
  const namespace = namespaceOf(reloadOrbId)
  if (!namespace) return

  // Notices go INSIDE the footer, above the buttons — not between the body and
  // the footer, and not next to the buttons.
  //
  // Three earlier placements each misaligned it. Inside `.buttons` it became a
  // flex sibling of Save and Cancel and shoved them sideways. In the body it
  // scrolled away with the JSON editor. Between body and footer it was flush to
  // the card while the editor sits inside the body's padding and the buttons sit
  // inside the footer's — three different left edges in one dialog.
  //
  // Inside the footer it inherits the footer's padding, so its left edge is the
  // Save button's left edge exactly. `.has-gate-notice` makes the footer wrap
  // (see main.scss) so the notice takes a full row of its own and the buttons
  // keep theirs.
  // `atEnd` orders the two notices deterministically. They are inserted at
  // different moments — the gate notice synchronously at init, the pending line
  // when its fetch resolves — so a plain prepend would order them by network
  // timing. The gate notice explains what the button does and comes first;
  // "already proposed" follows it, and both stay above the action row.
  function addNotice(el, { atEnd = false } = {}) {
    const foot = btn && btn.closest('.modal-card')?.querySelector('.modal-card-foot')
    if (foot) {
      el.classList.add('js-gate-notice')
      foot.classList.add('has-gate-notice')
      foot.insertBefore(el, atEnd ? btn.closest('.buttons') : foot.firstChild)
    } else if (btn && btn.parentNode) {
      btn.parentNode.insertBefore(el, btn)
    }
  }

  // addTitleField gives the proposer the one thing a diff cannot supply.
  //
  // Prefilled with the entity name and selected on first focus, so replacing it
  // is one gesture and accepting it is none. Left untouched (or cleared), the
  // submit path falls back to the fully derived label — entity plus field count
  // — rather than storing the bare entity name, which is what made the review
  // page look like it had a title when it did not.
  //
  // Built with DOM APIs, not an HTML string: the value is user text on the way
  // back in, and there is no esc() in this module to get it wrong with.
  function addTitleField(mode) {
    if (!btn) return null
    const card = btn.closest('.modal-card')
    if (card && card.querySelector('#cr-propose-title')) return null

    // Literally the same function the submit path falls back to, so the
    // prefilled value and the stored-when-blank value cannot drift apart.
    const entity = fallbackTitle(reloadOrbId)

    const wrap = document.createElement('div')
    wrap.className = 'field mb-2'

    const label = document.createElement('label')
    label.className = 'label is-size-7 mb-1'
    label.setAttribute('for', 'cr-propose-title')
    label.textContent = 'Change request title'
    wrap.appendChild(label)

    const control = document.createElement('div')
    control.className = 'control'
    const input = document.createElement('input')
    input.className = 'input is-small'
    input.id = 'cr-propose-title'
    input.type = 'text'
    // Matches the API bound, which matches the varchar(255) column.
    input.maxLength = 255
    input.value = entity
    control.appendChild(input)
    wrap.appendChild(control)

    // Only the privileged footer needs this: there, one of the two buttons
    // ignores the field, and nothing else on screen says so. In the gated
    // footer Propose is the only way out, so a help line would be noise.
    if (mode === 'privileged') {
      const help = document.createElement('p')
      help.className = 'help'
      help.textContent = 'Used when proposing. Ignored by Save directly.'
      wrap.appendChild(help)
    }

    addNotice(wrap, { atEnd: true })
    input.addEventListener('focus', () => input.select(), { once: true })
    return input
  }

  // addProposeButton puts a second action next to Save for a caller who may
  // bypass, so both destinations are one click away.
  //
  // Owned here rather than in each page's modal wiring: four copies of "does
  // this footer need a propose button?" is exactly the drift this module exists
  // to prevent, and the answer depends on a policy lookup only this function
  // makes. Pages keep wiring their own Save button and know nothing about it.
  //
  // The button is created only in the privileged branch, so a gated caller
  // never gets a control that would 403, and an ungated one never sees a footer
  // that differs from the pre-approval-engine UI by so much as a pixel.
  function addProposeButton() {
    if (!btn || !btn.parentNode || !proposeNow) return null
    if (btn.parentNode.querySelector('[data-testid="propose-change"]')) return null

    const propose = document.createElement('button')
    propose.className = 'button is-success'
    propose.type = 'button'
    propose.setAttribute('data-testid', 'propose-change')
    propose.textContent = 'Propose change'
    btn.parentNode.insertBefore(propose, btn)

    propose.addEventListener('click', async () => {
      propose.classList.add('is-loading')
      propose.disabled = true
      // Disable the sibling too: the two buttons submit the same edit to
      // different destinations, and a second click mid-flight would either
      // write the change it is currently proposing or propose it twice.
      btn.disabled = true
      try {
        if (await proposeNow()) {
          modal.classList.remove('is-active')
          document.documentElement.style.overflow = ''
        }
      } finally {
        propose.classList.remove('is-loading')
        propose.disabled = false
        btn.disabled = false
      }
    })
    return propose
  }

  const notice = document.createElement('div')
  notice.className = 'is-size-7'
  notice.style.display = 'none'
  addNotice(notice)

  // Notices are TEXT, not boxes. Colour in this footer belongs to the actions:
  // once Propose, Save directly and Cancel each carry a hue, a tinted panel
  // above them is a fourth coloured rectangle competing with three buttons, and
  // the eye has nowhere to land. An icon carries the same urgency a filled
  // panel did, in one glyph.
  const say = (icon, html) => {
    notice.className = 'is-size-7 js-gate-notice'
    notice.innerHTML = '<span class="icon-text"><span class="icon ' + icon.cls
      + '"><i class="' + icon.i + '"></i></span><span>' + html + '</span></span>'
    notice.style.display = ''
  }

  // EVERY type in the tree, not just the root. A type-scoped policy governing a
  // CHILD (say IdracSettings but not Server) used to be invisible here: the
  // modal offered a plain Save, and the child's mutation then refused 403
  // mid-sequence — after the parent had already been written. Asking about the
  // whole tree is the only way the answer can match what the save will do.
  const q = new URLSearchParams({ namespace })
  const kinds = new Set()
  if (rootKind) kinds.add(rootKind)
  for (const t of targets || []) if (t.kind) kinds.add(t.kind)
  for (const k of kinds) q.append('type', k)
  fetch(BASE + '/api/v1/approval-policies/resolve?' + q.toString(), { headers: { Accept: 'application/json' } })
    .then(r => r.ok ? r.json() : null)
    .then(p => {
      if (!p || !p.required) return
      if (p.callerMayBypass) {
        setMode('privileged')
        // A bypass-capable caller gets BOTH paths, and review is the primary
        // one. Being allowed to skip review is not the same as wanting to: the
        // people holding the bypass role are also the ones most likely to want
        // a second pair of eyes on a production edit, and until this button
        // existed their only route to a change request was to lose the role.
        //
        // Propose keeps the green primary treatment every other Save in the app
        // has, so the habitual click is the reviewed one. Direct write is solid
        // amber: caution, distinct from both the green primary and the plain
        // Cancel beside it.
        //
        // NO notice here, deliberately. A paragraph explaining that this role
        // may write directly said what the two buttons already say — the word
        // "directly", set against "Propose change", IS the statement that this
        // one skips review. The prose was a third thing to read before a choice
        // the labels had already made obvious. The one fact the labels cannot
        // carry — that the bypass is recorded — rides on the button's tooltip.
        addProposeButton()
        addTitleField('privileged')
        if (btn) {
          btn.textContent = 'Save directly'
          btn.classList.remove('is-success')
          btn.classList.add('is-warning')
          btn.title = 'Writes straight to intent, skipping review. Recorded in the audit log as a privileged write.'
        }
      } else {
        setMode('propose')
        addTitleField('propose')
        if (btn) btn.textContent = 'Propose change'
        // Says what happens and what does NOT. "changing intent" was orbital's
        // own vocabulary leaking into a sentence aimed at whoever is editing.
        say({ cls: 'has-text-info', i: 'fa-solid fa-circle-info' },
          '<strong>Needs approval.</strong> Your edit goes for review — '
          + 'nothing changes until someone approves it.')
      }
    })
    .catch(() => {})

  // Ask about the whole item, not just its root node. An edit to a subgraph member
  // is recorded against the CHILD's orbId — a maintenance edit lands as
  // `<ns>:server-maintenance-<serial>` — so the root orbId alone reports
  // "nothing in flight" while a proposal for this very modal sits open.
  //
  // Two sources, unioned: what the page rendered (data-subgraph-orb-ids, the
  // children that EXIST) and what this modal can edit (targets, which include a
  // child that does not exist yet and whose orbId a proposal would create).
  const scope = new Set(subgraphOrbIds(reloadOrbId))
  for (const t of targets || []) if (t.orbId) scope.add(t.orbId)

  activeChangeRequestsFor([...scope])
    .then(j => {
      if (!j || !j.total) return
      const cr = (j.items || [])[0]
      const link = cr ? ' <a href="' + BASE + '/change-requests/' + encodeURIComponent(cr.id) + '">Review it</a>.' : ''
      const pending = document.createElement('div')
      pending.className = 'is-size-7'
      pending.setAttribute('data-testid', 'pending-change-notice')
      // Amber survives as the ICON, not as a panel. This line has to be noticed
      // — it is what stops someone retyping an edit a colleague already
      // proposed — but a filled amber box next to three coloured buttons made
      // the footer read as four competing alerts.
      pending.innerHTML = '<span class="icon-text"><span class="icon has-text-warning">'
        + '<i class="fa-solid fa-triangle-exclamation"></i></span><span>'
        + '<strong>' + j.total + ' change' + (j.total === 1 ? '' : 's')
        + ' already proposed</strong> for this item.' + link + '</span></span>'
      addNotice(pending, { atEnd: true })
    })
}

// fallbackTitle names the thing being changed and nothing else — it is what a
// proposal is called when nobody named it.
//
// It used to append "· N fields", on the reasoning that a count makes a
// generated value read as a label rather than as a human title. The queue then
// gained a dedicated Change column carrying exactly that count, so the tail
// became the same fact twice on one row. It also made accepting the prefill
// differ from leaving the box empty, which nobody would predict.
//
// It also used to say "Update <entity>" when it could not count any fields —
// i.e. for a create-only changeset, the least update-like case there is. One
// form for every branch instead.
//
// This is a FALLBACK, not a design: the title is the proposer's to write, and
// addTitleField prefills this same string so the two can never disagree.
function fallbackTitle(rootOrbId) {
  return String(rootOrbId).replace(/^[^:]+:/, '')
}

// proposeChange opens a change request from the edit the user just made and
// leaves the user where they were.
//
// It used to navigate to the new request's review page, on the reasoning that a
// proposal is the start of a review rather than an end state. That was wrong in
// practice: proposing is a save, and a save that teleports you out of the thing
// you were editing breaks the flow — especially when the next edit is on the
// same server. It also made the gated path behave differently from the ordinary
// one for no reason the user asked for.
//
// Reloading the fragment instead is what surfaces the answer: the entity's
// pending-change banner appears ("1 change in review for this item or something
// in its subgraph — …"), naming the request and linking to it. The confirmation and the
// way through are the same element, and the user chooses when to leave.
async function proposeChange({
  namespace, rootTarget, rootOrbId, rootScalars, rootBefore, rootRemove,
  changes, wrappersNeeded, foldedOrbIds, showError, reloadFn,
}) {
  const changeset = buildChangeset({
    namespace, rootTarget, rootOrbId, rootScalars, rootBefore, rootRemove,
    changes, wrappersNeeded, foldedOrbIds,
  })
  if (!changeset.changes.length) {
    showError('Nothing to propose — no fields changed.')
    return false
  }

  // The proposer's title wins; the entity name is the fallback. Accepting the
  // prefill and clearing the box produce the SAME stored title, because the
  // prefill IS the fallback — there is no third string that appears only when
  // you leave the field alone.
  const titleInput = document.getElementById('cr-propose-title')
  const typed = titleInput ? titleInput.value.trim() : ''
  const title = typed || fallbackTitle(rootOrbId)
  let resp
  try {
    resp = await fetch(BASE + '/api/v1/change-requests', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ title, namespace, changes: changeset.changes }),
    })
  } catch (_) {
    showError('Request failed — check your connection and try again.')
    return false
  }

  const body = await resp.json().catch(() => ({}))
  if (!resp.ok) {
    // The validator reports EVERY problem at once, so show them all rather than
    // the first — the whole point is one round-trip's worth of fixes.
    if (body.problems && body.problems.length) {
      showError(body.problems.map(p => (p.field ? p.field + ': ' : '') + p.message).join(' · '))
    } else {
      showError(apiErrorFromBody(body, 'Could not open a change request'))
    }
    return false
  }

  // Same as an ordinary save: reload the fragment so the page reflects reality.
  // Here that reality is "a change is in review", which the banner states.
  if (reloadFn) await reloadFn(rootOrbId)
  return true
}

// initConfigItemEditor wires the JSON editor + submit button + targets into a
// working edit modal. Call this once per modal open (the cluster/server/dc
// page-specific code is responsible for opening the modal and wiring this in).
//
// Returns the submit handler so the page can attach it to the Save button.
// Captures snapshots at the moment of call, so the page should call this
// AFTER editor.set(...) has been called with the initial state.
export function initConfigItemEditor({
  modal,            // the modal DOM element (used for currentUser, reload target)
  editor,           // JSONEditor instance
  initialState,     // parsed object — what the editor was populated with
  targets,          // [{ path, kind, orbId, fields, payloadField, parentInverseField?, parentOrbId?, parentWrapper? }]
  reloadOrbId,      // orbId to reload the fragment for (the root parent)
  reloadFn,         // function(orbId) → Promise — page-specific fragment reload
  showError,        // function(msg) — render error to the user
  clearError,       // function() — clear previous error
  submitBtnId,      // optional: id of the Save button, so this module can relabel it
}) {
  // How this edit will be written, resolved ONCE here.
  //
  //   save        — ordinary mutation, exactly as before this feature existed
  //   propose     — the class needs review; Save opens a change request instead
  //   privileged  — the class needs review, but this caller may bypass it
  //
  // Resolved in the module, not per page, because four copies of "am I gated?"
  // is the drift pattern this codebase has been bitten by before. Pages say
  // which button to label; they never ask the policy themselves.
  let mode = 'save'
  // The views document this tree was built from. Sent on every write so the
  // server can refuse a save opened under a view that has since changed —
  // without it, a member dropped from a view reads as "the user cleared this"
  // and the save emits a `remove` for an entity nobody touched.
  const viewsHash = (modal && modal.dataset && modal.dataset.viewsHash) || ''
  const writeHeaders = () => viewsHash
    ? { 'Content-Type': 'application/json', 'X-Orbital-Views': viewsHash }
    : { 'Content-Type': 'application/json' }
  const namespaceOf = (orbId) => String(orbId || '').split(':')[0]
  const rootKind = (targets.find(t => t.path.length === 0) || {}).kind
  wireMemberLists(modal, namespaceOf(reloadOrbId))

  // Forward reference. applyGateState resolves the policy asynchronously and may
  // add a Propose button that submits the very handler defined below it. The
  // indirection is read at click time, never at wiring time, so the order is
  // safe — but it must be a closure, not a direct reference to `submit`.
  let submit = null
  applyGateState({
    modal, submitBtnId, reloadOrbId, rootKind, targets, namespaceOf,
    setMode: (m) => { mode = m },
    proposeNow: () => submit ? submit({ forcePropose: true }) : false,
  })

  // Snapshot every target's subtree at this moment. Each snapshot is a JSON
  // string of the field map (or null if the subtree didn't exist).
  const snapshots = new Map()
  for (const t of targets) {
    const sub = t.path.length === 0
      ? rootWithoutSubtrees(initialState, targets)
      : subtreeFor(initialState, t)
    snapshots.set(snapshotKey(t), JSON.stringify(sub ?? null))
  }

  // Returns the click handler the page attaches to its Save button.
  //
  // `forcePropose` is how the Propose button reuses it: identical diff, identical
  // validation, different destination. Recomputing the changeset in a second
  // handler would be the one place the two paths could disagree about what the
  // user actually edited.
  submit = async function onSubmit(opts) {
    clearError()

    let current
    try { current = JSON.parse(editor.get().text) } catch (_) {
      showError('Invalid JSON — fix the syntax and try again.')
      return false
    }

    const currentUser = modal.dataset.currentUser || ''
    const now = new Date().toISOString()

    // Rows added and deleted through the modal's controls, never the JSON array.
    const members = memberEdits(modal, namespaceOf(reloadOrbId))
    if (members.error) {
      showError(members.error)
      return false
    }
    const deleting = new Set(members.deletes.map(d => d.orbId))
    const memberChanged = members.addIds.length > 0 || deleting.size > 0

    // For each target, determine: did this entity change? did it previously exist?
    const changes = []
    for (const t of targets) {
      if (deleting.has(t.orbId)) continue // its edits go with it
      const currentSub = t.path.length === 0
        ? rootWithoutSubtrees(current, targets)
        : subtreeFor(current, t)
      const before = JSON.parse(snapshots.get(snapshotKey(t)))
      const changed = JSON.stringify(currentSub ?? null) !== JSON.stringify(before)
      const existed = before != null
      if (changed) changes.push({ target: t, currentSub, existed, before })
    }

    // Refuse BEFORE any mutation is sent. A partial save that also silently
    // discarded a typo would be the worst of both: some fields written, one
    // quietly lost, and a success toast over the top.
    const unknown = []
    for (const ch of changes) {
      for (const k of unknownKeys(ch.target, ch.currentSub)) {
        if (!unknown.includes(k)) unknown.push(k)
      }
    }
    if (unknown.length > 0) {
      showError(
        (unknown.length === 1 ? 'Unknown field ' : 'Unknown fields ') +
        unknown.map(k => `"${k}"`).join(', ') +
        ' — not editable on this type. Check the spelling, or remove the key.')
      return false
    }

    // Re-pointed edges ride on the root update, sharing its version guard.
    // Computed BEFORE the no-change gate: `changes` comes from the JSON tree,
    // so a relation-only save is `changes.length === 0` and closed the modal
    // reporting success without writing.
    const relEdits = relationEdits(modal)
    const relChanged = Object.keys(relEdits.set).length > 0 || Object.keys(relEdits.remove).length > 0
    // A row's re-pointed edge rides on that row's own update, sharing its version guard.
    const rowRelEdits = rowRelationEdits(modal)
    for (const id of deleting) delete rowRelEdits[id]
    const rowRelChanged = Object.keys(rowRelEdits).length > 0

    if (changes.length === 0 && !relChanged && !rowRelChanged && !memberChanged) {
      // Save closes silently: there is nothing to persist, and reporting that
      // as a problem would be noise.
      //
      // Propose must NOT. A modal that closes on a button labelled "Propose
      // change" reads as "a request was created" — and the reader would then go
      // looking in the queue for one that does not exist. The two buttons owe
      // different answers to the same no-op.
      if (mode === 'propose' || (opts && opts.forcePropose)) {
        showError('Nothing to propose — no fields changed.')
        return false
      }
      return true
    }

    // Fields declared in the schema as `String # json` round-trip through
    // the editor as nested objects (the page handler parses them for nice
    // display); on submit they must be re-stringified or DGraph rejects with
    // "cannot use as String". The set of such fields per target type is
    // emitted by configitems.BuildEditTargets as JSONStringFields.
    // Build the `set` map (for update) or `input` map (for add) of scalar field
    // values from a target's currentSub — the JSON editor's post-submit shape.
    // Empty values are skipped; see removePayload for how they're cleared.
    // Metadata for entities created as a NESTED subtree inside an update{Root}
    // `set` (first-time wrapper + children). The GraphQL proxy stamps
    // createdBy/At + updatedBy/At + version on top-level update `set` maps and
    // top-level add inputs, but does NOT recurse into nested objects within a
    // set — so these nested nodes must carry their own. Do NOT remove: top-level
    // edits/adds are server-stamped (see graphql.go), nested creates are not.
    const configItemDefaults = () => ({
      version: 1,
      createdBy: currentUser, createdAt: now,
      updatedBy: currentUser, updatedAt: now,
    })

    // First-time-create of a child entity requires its wrapper (e.g.
    // ClusterBackup) to exist before the child can link to it. Prior design
    // dispatched wrapper-link + child-add in parallel, which raced DGraph
    // into auto-creating a partial wrapper node (fails NotEmpty on
    // namespace). Fix: fold the wrapper + all its new children into ONE
    // nested update{Root} mutation. DGraph's nested-write semantics create
    // the whole subtree atomically. Editing existing children is unaffected
    // — they still get targeted update{Kind} mutations.
    //
    // A wrapper "needs creation" if NO sibling under the same parentOrbId
    // was present in the pre-submit snapshot.
    const wrappersNeeded = new Map() // wrapper.orbId → wrapper
    for (const ch of changes) {
      if (ch.existed) continue
      const w = ch.target.parentWrapper
      if (!w) continue
      const siblingExisted = targets.some(other =>
        other !== ch.target &&
        other.parentOrbId === ch.target.parentOrbId &&
        JSON.parse(snapshots.get(snapshotKey(other))) != null
      )
      if (!siblingExisted && !wrappersNeeded.has(w.orbId)) {
        wrappersNeeded.set(w.orbId, w)
      }
    }

    // Compose the root's update set: root scalar edits (if the root itself
    // changed) plus one nested subtree per wrapper that needs creation.
    // Whether or not this rootSet ends up non-empty determines if we emit
    // an update{Root} mutation at all.
    const rootTarget = targets.find(t => t.path.length === 0)
    let rootSet = null
    const rootChange = changes.find(ch => ch.target.path.length === 0)
    if (rootChange) {
      rootSet = { ...scalarPayload(rootChange.target, rootChange.currentSub || {}) }
    }
    if (relChanged && rootSet === null) rootSet = {}
    if (relChanged) Object.assign(rootSet, relEdits.set)
    // New rows are nested in the root update, under its version guard.
    if (members.addIds.length > 0) {
      if (rootSet === null) rootSet = {}
      for (const [field, entries] of Object.entries(members.adds)) {
        rootSet[field] = entries.map(e => ({ ...configItemDefaults(), ...e }))
      }
    }
    // Children folded into rootSet — tracked so the per-target loop skips
    // them (otherwise we'd double-emit them as separate add mutations).
    const foldedOrbIds = new Set()
    for (const w of wrappersNeeded.values()) {
      if (rootSet === null) {
        rootSet = {}
      }
      // Wrapper metadata. `@hasInverse` on wrapper.cluster fills back to root
      // automatically when root sets `[w.parentField] = wrapper`, so we don't
      // need to set the wrapper's back-reference here.
      const wrapperNode = {
        orbId: w.orbId, name: w.name, namespace: w.namespace,
        ...configItemDefaults(),
      }
      // Fold every new child of this wrapper as a nested object. Field name
      // on the wrapper for each child = last segment of the child's path
      // (e.g. path=["backup","velero"] → "velero"). DGraph @hasInverse fills
      // the child's back-reference automatically.
      for (const ch of changes) {
        if (ch.existed) continue
        if (ch.target.parentOrbId !== w.orbId) continue
        const t = ch.target
        const childField = t.path[t.path.length - 1]
        wrapperNode[childField] = {
          orbId: t.orbId, name: deriveName(t),
          namespace: t.namespace || '',
          ...configItemDefaults(),
          ...scalarPayload(t, ch.currentSub || {}),
        }
        foldedOrbIds.add(t.orbId)
      }
      rootSet[w.parentField] = wrapperNode
    }

    // Build the call list. Root subtree (if any) plus per-target mutations
    // for everything not folded above. Everything is independent at this
    // point — no cross-call ordering dependencies — so parallel is safe.
    const calls = []
    // labels[i] names calls[i], kept ALONGSIDE rather than on the call object:
    // the call is JSON.stringify'd straight into the request body, and a stray
    // field would travel to DGraph. Used only to say which entities landed when
    // a later call fails.
    const labels = []
    const isCreate = []
    const push = (call, label, create) => { calls.push(call); labels.push(label); isCreate.push(!!create) }

    if (rootSet !== null) {
      push(buildUpdateCall({
        kind: rootTarget.kind, orbId: reloadOrbId, set: rootSet, payloadField: rootTarget.payloadField,
        remove: {
          ...(rootChange ? removePayload(rootTarget, rootChange.before, rootChange.currentSub) : {}),
          ...relEdits.remove,
        },
        version: rootTarget.version,
      }), shortLabel({ kind: rootTarget.kind, orbId: reloadOrbId }) +
        (members.addIds.length ? ' with new ' + members.addIds.map(id => shortLabel({ orbId: id })).join(', ') : ''), false)
    }
    for (const ch of changes) {
      const t = ch.target
      if (t.path.length === 0) continue     // root already handled
      if (foldedOrbIds.has(t.orbId)) continue // subtree-folded into root update
      const sub = ch.currentSub || {}
      if (ch.existed) {
        // EDIT — canonical update{Kind} triggers the diff renderer.
        const rel = rowRelEdits[t.orbId] || { set: {}, remove: {} }
        delete rowRelEdits[t.orbId]
        push(buildUpdateCall({
          kind: t.kind, orbId: t.orbId, payloadField: t.payloadField,
          set: { ...scalarPayload(t, sub), ...rel.set },
          remove: { ...removePayload(t, ch.before, sub), ...rel.remove },
          version: t.version,
        }), shortLabel(t), false)
      } else {
        // CREATE under an already-existing wrapper (sibling exists).
        const input = {
          orbId: t.orbId, name: deriveName(t),
          namespace: t.namespace || '',
          ...configItemDefaults(),
          ...scalarPayload(t, sub),
        }
        if (t.parentInverseField && t.parentOrbId) {
          input[t.parentInverseField] = { orbId: t.parentOrbId }
        }
        push(buildAddCall({ kind: t.kind, input, payloadField: t.payloadField }), shortLabel(t), true)
      }
    }

    // Rows whose only change is a re-pointed edge.
    for (const [orbId, rel] of Object.entries(rowRelEdits)) {
      const t = rowTarget(modal, targets, orbId)
      if (!t) continue
      push(buildUpdateCall({
        kind: t.kind, orbId, payloadField: t.payloadField,
        set: rel.set, remove: rel.remove, version: t.version,
      }), shortLabel(t), false)
    }

    // Order: root first — it may CREATE the wrappers the calls below reference
    // by orbId, so it cannot move. Then creates, then updates: a create is the
    // likelier failure (required fields, validation), and with sequential
    // dispatch whatever fails first means everything after it never wrote.
    {
      const head = rootSet !== null ? 1 : 0
      const rest = calls.slice(head).map((c, i) => ({ c, l: labels[head + i], k: isCreate[head + i] }))
      rest.sort((a, b) => Number(!a.k) - Number(!b.k)) // creates (true) first; stable otherwise
      rest.forEach((e, i) => { calls[head + i] = e.c; labels[head + i] = e.l; isCreate[head + i] = e.k })
    }
    // Deletes go last: if anything before them fails, none is sent.
    for (const d of members.deletes) {
      const filter = { orbId: { eq: d.orbId } }
      if (Number.isInteger(d.version) && d.version > 0) filter.version = { eq: d.version }
      push({
        query: `mutation Delete${d.kind}($filter: ${d.kind}Filter!) { delete${d.kind}(filter: $filter) { numUids } }`,
        variables: { filter },
      }, shortLabel(d) + ' (delete)', false)
    }

    // The proposal path. Same computed edit, different destination: a change
    // request rather than the graph. Nothing is written here — that is the
    // point of the gate.
    if (mode === 'propose' || (opts && opts.forcePropose)) {
      if (rowRelChanged || memberChanged) {
        showError('Adding or deleting a row, or changing a row\'s reference, cannot be proposed yet. Save it directly, or propose the other changes without it.')
        return false
      }
      return await proposeChange({
        namespace: namespaceOf(reloadOrbId),
        rootTarget, rootOrbId: reloadOrbId,
        rootScalars: rootSet, rootBefore: rootChange ? rootChange.before : null,
        rootRemove: {
          ...(rootChange ? removePayload(rootTarget, rootChange.before, rootChange.currentSub) : {}),
          ...relEdits.remove,
        },
        changes, wrappersNeeded, foldedOrbIds,
        showError, reloadFn,
      })
    }

    // PRE-FLIGHT. Every failure orbital can see in advance is checked here,
    // before the first write, so it becomes a refusal that changed nothing
    // rather than a partial edit.
    //
    // The window this closes is the big one: without it, each mutation
    // discovers its own staleness mid-sequence, so the exposure is
    // modal-open-to-save — minutes, while a human reads a form. With it the
    // exposure is pre-flight-to-write: milliseconds.
    //
    // It is NOT the guarantee. The server's per-mutation `version` check is,
    // and it still runs. This only stops us from writing half a tree.
    if (members.addIds.length > 0) {
      let taken
      try {
        taken = await orbIdsInUse(members.addIds)
      } catch (_) {
        showError('Could not check the new rows\' Orb IDs — nothing was saved. Try again.')
        return false
      }
      // An existing id would be LINKED and moved off its own parent.
      if (taken.length) {
        showError('Nothing was saved: ' + taken[0] + ' already exists, and a new row with that Orb ID would re-parent it.')
        return false
      }
    }
    const refOnly = Object.keys(rowRelEdits).map(id => rowTarget(modal, targets, id)).filter(Boolean)
      .map(t => ({ orbId: t.orbId, kind: t.kind, version: t.version }))
    const stale = await staleTargets(changes, rootSet !== null, rootTarget, reloadOrbId, [...members.deletes, ...refOnly])
    if (stale === null) {
      showError('Could not check for concurrent edits — nothing was saved. Try again.')
      return false
    }
    if (stale.length > 0) {
      showError('Nothing was saved: ' + stale.join(', ')
        + (stale.length === 1 ? ' was' : ' were') + ' changed by someone else. Reload and try again.')
      return false
    }

    // Sequential, fail-fast — NOT Promise.all.
    //
    // Parallel meant every call landed regardless: a failure on item 2 still
    // committed items 1 and 3, and the operator was told "conflict" while two
    // thirds of the edit was in the graph. Sequential bounds the damage to the
    // items BEFORE the failure; everything after never fires.
    //
    // This is not atomicity. It is the smallest blast radius GraphQL allows —
    // DGraph runs each mutation as its own transaction (docs/reference/DGRAPH.md).
    const responses = []
    const applied = []
    for (let i = 0; i < calls.length; i++) {
      const call = calls[i]
      let r
      try {
        r = await fetch(BASE + '/graphql', {
          method: 'POST',
          headers: writeHeaders(),
          body: JSON.stringify(call),
        })
      } catch (_) {
        showError(partialMsg(applied, 'the connection failed'))
        return false
      }
      responses.push(r)
      if (!r.ok) break
      const peek = await r.clone().json().catch(() => null)
      if (peek && gqlErrorMessage(peek)) break
      // A mutation that MATCHED NOTHING is a 200 with no errors array — "not an
      // error" is a documented DGraph property (docs/reference/DGRAPH.md), and
      // orbital only converts it to a 409 when `variables.version` guards it.
      // A delete is guarded by its filter instead, so a stale one lands here.
      if (matchedNothing(peek)) {
        showError(partialMsg(applied, `${labels[i] || 'An entity'} was not written: it changed or was deleted since this dialog opened`))
        return false
      }
      applied.push(labels[i] || 'an entity')
    }

    // Fail-fast on the first error.
    for (const r of responses) {
      if (!r.ok) {
        if (r.status === 409) {
          const body = await r.json().catch(() => ({}))
          showError(partialMsg(applied, apiErrorFromBody(body, 'Someone else changed this while the dialog was open')))
        } else if (r.status === 403) {
          const body = await r.json().catch(() => ({}))
          if (body.code === 'APPROVAL_REQUIRED') {
            // The policy changed between opening this modal and saving, so the
            // resolved mode was stale. A refusal must never dead-end when the
            // remedy is one click away and we are holding the exact edit it
            // needs — so offer it rather than reporting a 403.
            // `error` only, not the hint: the hint on an APPROVAL_REQUIRED
            // refusal tells the caller to open a change request, and this
            // prompt is that change request one click away. Rendering both
            // would state the remedy twice.
            if (rowRelChanged || memberChanged) {
              showError(partialMsg(applied, apiErrorFromBody(body, 'This change needs approval')) +
                ' Adding or deleting a row, or changing a row\'s reference, cannot be proposed yet.')
              return false
            }
            if (confirm((body.error || 'This change needs approval.') + '\n\nOpen a change request with this edit?')) {
              return await proposeChange({
                namespace: namespaceOf(reloadOrbId),
                rootTarget, rootOrbId: reloadOrbId,
                rootScalars: rootSet, rootBefore: rootChange ? rootChange.before : null,
        rootRemove: {
          ...(rootChange ? removePayload(rootTarget, rootChange.before, rootChange.currentSub) : {}),
          ...relEdits.remove,
        },
                changes, wrappersNeeded, foldedOrbIds,
                showError, reloadFn,
              })
            }
            showError(partialMsg(applied, apiErrorFromBody(body, 'This change needs approval')))
          } else {
            showError(partialMsg(applied, apiErrorFromBody(body, 'You do not have permission to make this change')))
          }
        } else {
          showError(partialMsg(applied, await apiErrorText(r, 'The save failed')))
        }
        return false
      }
      const body = await r.json()
      const errMsg = gqlErrorMessage(body)
      if (errMsg) { showError(errMsg); return false }
    }

    // All good. Trigger the fragment reload via the page-provided helper.
    if (reloadFn) await reloadFn(reloadOrbId)
    return true
  }

  return submit
}

function snapshotKey(target) {
  // orbId included: every target of one editable LIST shares a kind AND a path,
  // so without it they would collide on a single slot and three of four racks
  // would diff against the wrong snapshot.
  return target.kind + '|' + target.path.join('.') + '|' + (target.orbId || '')
}

// deriveName returns a default `name` for a new entity. The orbId convention
// is `<namespace>:<id>` so we derive name from the trailing segment.
function deriveName(target) {
  const orbId = target.orbId || ''
  const idx = orbId.indexOf(':')
  return idx >= 0 ? orbId.slice(idx + 1) : orbId
}

// Expose for non-ES-module callers (orbital.js, orb.js) that use the window bridge.

// safeDomId re-export for any consumer that needs to look up DOM ids.
export { safeDomId }
