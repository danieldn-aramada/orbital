package handler

import (
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/armada/orbital/internal/configitems"
	"github.com/armada/orbital/internal/web/data/component"
	"github.com/armada/orbital/internal/web/data/layout"
	"github.com/armada/orbital/internal/web/data/page"
	"github.com/labstack/echo/v4"
)

// GenericRenderer serves /{slug} and /{slug}/{id} for ANY ConfigItem type.
//
// It lives apart from orbital's UI handler because ORB renders the same pages.
// The only orbital-specific things these handlers touched were `base` and
// `render` — each app owns its own template map and its own page chrome — so
// those are injected and everything else is shared. Two apps, one renderer; a
// second copy is how the two would drift.
type GenericRenderer struct {
	fields         *SharedFields
	dgraphURL      string
	logger         *slog.Logger
	basePath       string
	base           func(echo.Context) layout.Base
	actions        func(echo.Context) layout.PageActions
	render         func(c echo.Context, name string, data any) error
	renderFragment func(c echo.Context, page, fragment string, data any) error
	listMaxRows    int
	rowCapSetting  string

	// editorMaxMembers caps how many members of one editable LIST the config
	// editor renders writable; editorCapSetting names the knob so the notice
	// can tell the reader which one to turn. Same pair, same reason, as
	// listMaxRows/rowCapSetting.
	editorMaxMembers int
	editorCapSetting string

	// deleteExec and deletePreview are orbital's cascade delete, served on the
	// page's own URL. Attached by the orbital server only, already wrapped in
	// its auth chain — orb is read-only and never sets them, so there both
	// routes stay 404.
	deleteExec    echo.HandlerFunc
	deletePreview echo.HandlerFunc
}

// SetDelete attaches the page-URL delete routes:
//
//	DELETE /{slug}/{orbId}                 the cascade delete
//	GET    /{slug}/{orbId}/delete-preview  what it would remove
//
// Each handler arrives wrapped in its own auth middleware: these dispatch from
// the Fallback, which the root group's routing never puts a middleware chain
// in front of.
func (g *GenericRenderer) SetDelete(execute, preview echo.HandlerFunc) {
	g.deleteExec, g.deletePreview = execute, preview
}

// DefaultListMaxRows is the row cap when the operator sets none.
//
// ~1.6 KB of rendered HTML per row (measured 2026-10-02 on /servers), so this
// is roughly 3 MB — enough headroom for ~50 data centers at today's densest
// type, and small enough that a page still renders promptly.
const DefaultListMaxRows = 2000

// listMaxRowsWarnAbove is where a configured value stops being a tuning choice
// and starts being a broken page: ~8 MB of HTML, which no browser renders
// pleasantly. Warned about, NOT clamped — overriding the operator's explicit
// number is not orbital's call, but letting them discover it in production
// without a word is not either.
const listMaxRowsWarnAbove = 5000

// WithRowCap sets the list-page row cap and names the setting that changes it.
//
// Both together because the truncation notice tells the operator what to raise,
// and the two apps answer that differently — ORBITAL_LIST_MAX_ROWS against
// ORB_LIST_MAX_ROWS. The caller knows which app it is; deriving it here from
// some other property would be a guess that silently goes wrong.
//
// A value <= 0 falls back to the default, so a caller that forgets this never
// serves an empty page.
func (g *GenericRenderer) WithRowCap(max int, setting string) *GenericRenderer {
	g.rowCapSetting = setting
	if max <= 0 {
		g.listMaxRows = DefaultListMaxRows
		return g
	}
	if max > listMaxRowsWarnAbove && g.logger != nil {
		g.logger.Warn("list row cap is very high; pages may become slow or unrenderable",
			"rows", max, "approx_html_mb", max*1600/(1024*1024),
			"setting", setting,
			"fix", "lower it, or use the API for bulk reads")
	}
	g.listMaxRows = max
	return g
}

// DefaultEditorMaxMembers is the fallback when no cap is configured. See
// config.EditorMaxMembers for why it is a judgement rather than a measurement.
const DefaultEditorMaxMembers = 20

// WithEditorMemberCap sets how many members of one editable list the editor
// renders writable. A value <= 0 falls back to the default, so a caller that
// forgets this never serves an editor with no members in it.
func (g *GenericRenderer) WithEditorMemberCap(max int, setting string) *GenericRenderer {
	g.editorCapSetting = setting
	g.editorMaxMembers = max
	if max <= 0 {
		g.editorMaxMembers = DefaultEditorMaxMembers
	}
	return g
}

// NewGenericRenderer builds a renderer for one app.
func NewGenericRenderer(
	fields *SharedFields,
	dgraphURL string,
	basePath string,
	logger *slog.Logger,
	base func(echo.Context) layout.Base,
	actions func(echo.Context) layout.PageActions,
	render func(c echo.Context, name string, data any) error,
	renderFragment func(c echo.Context, page, fragment string, data any) error,
) *GenericRenderer {
	return &GenericRenderer{
		fields: fields, dgraphURL: dgraphURL, basePath: basePath, logger: logger,
		base: base, actions: actions, render: render, renderFragment: renderFragment,
	}
}

// List renders /{slug} for any ConfigItem type.
func (g *GenericRenderer) List(c echo.Context) error {
	slug := c.Param("slug")
	data := page.Generic{Base: g.base(c), PageTitle: slug}

	views, err := g.fields.Views(c.Request().Context())
	if err != nil {
		g.logger.Warn("generic list: cannot resolve views", "slug", slug, "err", err)
		data.Unavailable = "Orbital cannot read the schema from DGraph, so it does not know what this page should show. It recovers on its own once DGraph is reachable — no restart needed."
		return g.render(c, "generic-list", data)
	}
	v, ok := viewBySlug(views, slug)
	if !ok {
		// A slug nothing declares is a 404, not an empty page: an empty page
		// would say "there are none of these", which is a different claim from
		// "there is no such kind".
		return echo.NewHTTPError(http.StatusNotFound, "no such view: "+slug)
	}
	data.View = v
	data.PageTitle = v.Label

	// An interface view's columns come partly from its implementations, so the
	// query needs to look them up by type.
	vs := configitems.ViewSet(views)
	byType := make(map[string]configitems.View, len(views))
	for _, vv := range views {
		byType[vv.Type] = vv
	}
	display := func(typeName string) []string { return byType[typeName].Display }
	viewOf := func(typeName string) configitems.View { return byType[typeName] }

	// COLUMN fields, not Display: an implementation's `tableHidden` has to hold
	// when its fields are unioned onto the interface's list, or a field kept off
	// every table reappears on the one page that unions several types.
	columnsOf := func(typeName string) []string { return byType[typeName].ColumnFields() }

	label := g.fieldLabeller(vs, v.Type)
	data.Columns = columnHeaders(listColumns(v, columnsOf), label)
	data.RefColumns = refHeaders(v.RefColumns, label)
	data.ComputedColumns = g.columnHeadersFor(vs, v.Columns)

	listLimit := g.listMaxRows
	if listLimit <= 0 {
		listLimit = DefaultListMaxRows
	}
	fields, err := runGraphQLAll(c.Request().Context(), g.dgraphURL, genericListQuery(v, viewOf, display, listLimit))
	if err != nil {
		g.logger.Warn("generic list query failed", "type", v.Type, "err", err)
		data.Unavailable = "Could not read " + v.Label + " from DGraph: " + err.Error()
		return g.render(c, "generic-list", data)
	}
	raw := fields["query"+v.Type]
	var rows []map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &rows); err != nil {
			g.logger.Warn("generic list decode failed", "type", v.Type, "err", err)
			data.Unavailable = "Could not decode " + v.Label + " from DGraph."
			return g.render(c, "generic-list", data)
		}
	}
	// Truncation is STATED, never silent.
	//
	// The query is capped, and a capped table that says nothing reads as the
	// complete set. The filterBy makes it worse: its options come from the rows
	// actually rendered and it filters that same window, so a filtered view
	// looks authoritative while being a slice of a slice.
	//
	// A missing or unparseable count leaves Total at 0 and the notice unshown —
	// the rows are still right, and inventing a number would be worse than
	// omitting one.
	var agg struct {
		Count int `json:"count"`
	}
	if c := fields["aggregate"+v.Type]; len(c) > 0 {
		_ = json.Unmarshal(c, &agg)
	}
	data.Total = agg.Count
	data.Truncated = isTruncated(len(rows), agg.Count, listLimit)
	data.RowCapSetting = g.rowCapSetting
	for _, r := range rows {
		row := stringifyRow(r)
		// Computed columns are keyed by their PATH, so the template reads them
		// the same way it reads any other cell.
		for _, c := range v.Columns {
			row[c.Path] = stringify(columnValue(r, c))
		}
		// The natural-key tail of the orbId, for a row with no name to label
		// itself with. Computed HERE because only the server knows this view's
		// `{type}` — JS stripping it by convention would mangle every type
		// whose pattern puts the token elsewhere (IdracSettings is
		// `<serviceTag>-idrac`).
		orbID, _ := row["orbId"].(string)
		row["naturalKey"] = naturalKeyOf(orbID, v.OrbIDType)
		data.Rows = append(data.Rows, row)
	}
	data.FilterBy = buildFilterBy(v, data.Columns, data.RefColumns, data.Rows)

	// The New-node form. Nil for a type that cannot be created — an interface
	// (no add<Interface> exists), or one whose orbId orbital does not mint — and
	// the template then renders no button rather than one that cannot work.
	if data.CanMutate {
		data.Create = buildCreateForm(c.Request().Context(), g.dgraphURL, v, byType,
			func(t string) func(string) string { return g.fieldLabeller(vs, t) },
			g.fields.Meta)
	}
	return g.render(c, "generic-list", data)
}

// columnValue pulls a computed column's value out of a row.
//
// The row holds the nested shape the query asked for —
// `{"kubernetesNode": {"cluster": {"name": "colo-prod"}}}` — and a table cell
// wants the one value at the end. A missing hop is a legitimate answer, not an
// error: a server with no Kubernetes node has no cluster, and the cell renders
// an em dash like any other absent value.
//
// A path through a list (`kubernetesNodes.role`) yields each distinct value
// once, in the order found, joined with ", ".
func columnValue(row map[string]any, c configitems.ViewColumn) any {
	segs := strings.Split(c.Path, ".")
	if c.IsCount {
		// `a.b.servers.count` is fetched as `a { b { serversAggregate { count } } }`,
		// so the response path replaces the list field and its `count` leaf with
		// the generated aggregate field.
		segs = append(append([]string{}, segs[:len(segs)-2]...), c.Field+"Aggregate", "count")
	}
	// An inline fragment does not nest in the RESPONSE — `... on ConfigItem
	// { name }` returns `name` at the same level — so the declared path walks
	// the result directly.
	vals := pathValues(row, segs)
	switch len(vals) {
	case 0:
		return nil
	case 1:
		return vals[0]
	}
	seen := map[string]bool{}
	parts := make([]string, 0, len(vals))
	for _, v := range vals {
		s := fmt.Sprint(stringify(v))
		if !seen[s] {
			seen[s] = true
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

// pathValues walks segs from cur, fanning out over every element of a list
// met along the way. A list AT the end is the value itself.
func pathValues(cur any, segs []string) []any {
	if cur == nil {
		return nil
	}
	if len(segs) == 0 {
		return []any{cur}
	}
	if list, ok := cur.([]any); ok {
		var out []any
		for _, e := range list {
			out = append(out, pathValues(e, segs)...)
		}
		return out
	}
	m, ok := cur.(map[string]any)
	if !ok {
		return nil
	}
	return pathValues(m[segs[0]], segs[1:])
}

// columnHeadersFor labels the computed columns by their LEAF field, so a path
// reads "Cluster" rather than "Kubernetes Node Cluster Name". Two paths with
// the same leaf would collide; the schema has none today and the label
// annotation is the escape hatch if one appears.
func (g *GenericRenderer) columnHeadersFor(views configitems.ViewSet, cols []configitems.ViewColumn) []page.ColumnHeader {
	out := make([]page.ColumnHeader, 0, len(cols))
	for _, c := range cols {
		// Labelled by the type the field BELONGS to, not the row's type: `gpu`
		// carries `label: GPU` on KubernetesNode, and Server's labeller has
		// never heard of it.
		out = append(out, page.ColumnHeader{Field: c.Path, Label: g.fieldLabeller(views, c.OwnerType)(c.Field)})
	}
	return out
}

// editableSet turns a field list into a template-indexable set.
func editableSet(fields []string) map[string]bool {
	out := make(map[string]bool, len(fields))
	for _, f := range fields {
		out[f] = true
	}
	return out
}

// isTruncated reports whether the row cap actually bit.
//
// Both conditions are load-bearing. A full page is not proof of truncation —
// a type with exactly `limit` rows fills the page and nothing is missing — and
// a total larger than the rows is not proof either, because a count fetched
// from a graph that changed under us could exceed a short page. Claiming
// truncation when none happened sends people hunting for rows that are all
// already there, which is its own kind of wrong answer.
//
// A zero total means the count was missing or unparseable: say nothing rather
// than invent a denominator.
func isTruncated(rows, total, limit int) bool {
	return rows >= limit && total > rows
}

// buildFilterBy resolves the view's `filterBy:` field into the control the template
// renders: which column index it filters, and the values present in it.
//
// Returns nil when the view declares no filterBy, and also when the column holds
// fewer than two distinct values — a dropdown whose only option selects
// everything is a control that cannot do anything, and one per page adds up.
func buildFilterBy(v configitems.View, cols []page.ColumnHeader, refs []page.RefHeader, rows []map[string]any) *page.FilterBy {
	if v.FilterBy == "" {
		return nil
	}
	// Column index must match the template's header order exactly: Name, then
	// scalar columns, then reference columns, then Orb ID.
	idx, label, isRef := -1, "", false
	for i, c := range cols {
		if c.Field == v.FilterBy {
			idx, label = i+1, c.Label
		}
	}
	if idx < 0 {
		for i, r := range refs {
			if r.Field == v.FilterBy {
				idx, label, isRef = len(cols)+1+i, r.Label, true
			}
		}
	}
	if idx < 0 {
		return nil
	}

	seen := map[string]bool{}
	for _, row := range rows {
		val := row[v.FilterBy]
		if isRef {
			// A reference cell renders the related entity's name.
			m, ok := val.(map[string]any)
			if !ok {
				continue
			}
			val = m["name"]
		}
		s, ok := val.(string)
		if !ok || s == "" {
			continue
		}
		seen[s] = true
	}
	if len(seen) < 2 {
		return nil
	}
	opts := make([]string, 0, len(seen))
	for s := range seen {
		opts = append(opts, s)
	}
	sort.Strings(opts)
	// "All Data Centers", not "All Data Center". The column heading is
	// singular because it heads one cell; the empty option names the whole
	// set. configitems.Pluralize already handles the awkward endings — the
	// "IdracSettings is already plural" case is exactly why it exists.
	return &page.FilterBy{Label: label, All: "All " + configitems.Pluralize(label), Column: idx, Options: opts}
}

// Detail renders /{slug}/{orbId} for any ConfigItem type.
//
// ONE view model: a ConfigItem is shown as a TAB on its list page, never as a
// page of its own. A direct navigation here — a pasted link, a bookmark, a
// ⌘-click from the table — redirects into the workspace with that tab open, and
// the HTMX request the tab then makes is what actually renders the body below.
//
// The hand-written handler this replaced did the same thing and worse: a
// non-HTMX request to /servers/<orbId> redirected to HOME, so the URL was not a
// link to anything. The full PAGE the migration introduced was never a design
// anyone chose — it arrived as a side effect of making every type routable, and
// it left the product with two layouts for one thing and a list whose first
// column looked like navigation but opened a tab.
func (g *GenericRenderer) Detail(c echo.Context) error {
	slug, orbID := c.Param("slug"), c.Param("orbId")

	if c.Request().Header.Get("HX-Request") != "true" {
		return echo.NewHTTPError(http.StatusNotFound,
			"not a page: "+g.basePath+"/"+slug+"/<orbId> is the fragment a detail tab fetches. "+
				"Open the item from "+g.basePath+"/"+slug+"?open=<orbId>")
	}

	data := page.GenericDetail{Base: g.base(c), PageTitle: orbID, OrbID: orbID}
	if g.actions != nil {
		data.Actions = g.actions(c)
	}

	views, err := g.fields.Views(c.Request().Context())
	if err != nil {
		g.logger.Warn("generic detail: cannot resolve views", "slug", slug, "err", err)
		data.Unavailable = "Orbital cannot read the schema from DGraph, so it does not know what this page should show. It recovers on its own once DGraph is reachable — no restart needed."
		return g.renderFragment(c, "generic-detail", "generic-detail-content", data)
	}
	v, ok := viewBySlug(views, slug)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "no such view: "+slug)
	}

	// The list this page belongs to is the one the reader came from, which for
	// an interface view is the INTERFACE — /clusters, not the concrete type's
	// own page. Captured before v is swapped below.
	data.ListSlug, data.ListLabel = v.Slug, v.Label

	if v.IsInterface {
		// An interface has no get query, so the concrete type is resolved from
		// the data. This is what lets one URL family — /clusters/<id> — serve
		// every implementation.
		concrete, rerr := resolveConcreteType(c.Request().Context(), g.dgraphURL, orbID)
		if rerr != nil {
			g.logger.Warn("generic detail: cannot resolve concrete type", "orbId", orbID, "err", rerr)
			data.View = v
			data.Unavailable = "Could not determine what kind of item " + orbID + " is: " + rerr.Error()
			return g.renderFragment(c, "generic-detail", "generic-detail-content", data)
		}
		if concrete == "" {
			return echo.NewHTTPError(http.StatusNotFound, "not found: "+orbID)
		}
		cv, known := viewByType(views, concrete)
		if !known {
			return echo.NewHTTPError(http.StatusNotFound, "no view for type "+concrete)
		}
		// The concrete type supplies its own FIELDS — an EksaKubernetesCluster
		// has clusterType and tinkerbellIP that the interface does not — but the
		// PAGE is the interface's, so the tab strip and the summary rows come
		// from there. The concrete type has no page of its own, which is exactly
		// what keeps one entry in the menu instead of one per provider.
		cv.Slug, cv.Label, cv.MenuWeight = v.Slug, v.Label, v.MenuWeight
		cv.Subgraph, cv.FilterBy = v.Subgraph, v.FilterBy
		v = cv
		// The patched view has to go back into the SET, not just into `v`.
		// Everything downstream — the edit targets, the subgraph-member fetch, the
		// labeller — looks the type up by name, and a set that still holds the
		// unpatched EksaKubernetesCluster hands them a view with no tabs. That
		// silently emptied the cluster editor: the data tree had `backup`, the
		// target list did not, so the write went nowhere.
		//
		// Copied rather than written in place: the resolver's slice is shared
		// by every request.
		patched := make([]configitems.View, len(views))
		copy(patched, views)
		for i := range patched {
			if patched[i].Type == concrete {
				patched[i] = cv
			}
		}
		views = patched
	}
	data.View = v
	if data.ListSlug == "" {
		data.ListSlug, data.ListLabel = v.Slug, v.Label
	}

	// The display lookup lets the query fetch a subgraph member's own fields, so
	// the editor has a subgraph to work with rather than just a link.
	vs := configitems.ViewSet(views)
	byType := make(map[string]configitems.View, len(views))
	for _, vv := range views {
		byType[vv.Type] = vv
	}
	display := func(typeName string) []string { return byType[typeName].Display }
	refColumns := func(typeName string) []configitems.ViewRefColumn { return byType[typeName].RefColumns }
	viewOf := func(typeName string) configitems.View { return byType[typeName] }

	raw, err := runGraphQL(c.Request().Context(), g.dgraphURL, genericDetailQuery(v, viewOf, display, refColumns, orbID), "get"+v.Type)
	if err != nil {
		// Retry WITHOUT reference columns before giving up.
		//
		// A reference column is one extra hop, and a single dangling edge
		// anywhere in the result kills the whole query: DGraph propagates a
		// missing non-nullable field to the ROOT, so one deleted node takes out
		// the entire page. The generic renderer traverses far more edges than a
		// hand-written page, which makes it much likelier to meet one.
		//
		// The page is worth more than the extra column, so degrade to it and
		// log loudly — the underlying data IS corrupt and somebody should fix
		// it, but not by staring at a blank page.
		noRefs := func(string) []configitems.ViewRefColumn { return nil }
		if retry, rerr := runGraphQL(c.Request().Context(), g.dgraphURL, genericDetailQuery(v, viewOf, display, noRefs, orbID), "get"+v.Type); rerr == nil {
			g.logger.Warn("generic detail: dropped reference columns after a query error — "+
				"this usually means a DANGLING EDGE, where something points at a deleted node",
				"type", v.Type, "orbId", orbID, "err", err)
			raw, err = retry, nil
			data.RefColumnsDropped = true
		}
	}
	if err != nil {
		g.logger.Warn("generic detail query failed", "type", v.Type, "orbId", orbID, "err", err)
		data.Unavailable = "Could not read this " + v.Type + " from DGraph: " + err.Error()
		return g.renderFragment(c, "generic-detail", "generic-detail-content", data)
	}
	var entity map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &entity); err != nil {
			data.Unavailable = "Could not decode this " + v.Type + " from DGraph."
			return g.renderFragment(c, "generic-detail", "generic-detail-content", data)
		}
	}
	if entity == nil {
		return echo.NewHTTPError(http.StatusNotFound, v.Type+" not found: "+orbID)
	}

	data.DomID = SafeDomID(orbID)
	data.NaturalKey = naturalKeyOf(orbID, v.OrbIDType)
	data.Entity = stringifyRow(entity)
	if n, ok := entity["name"].(string); ok && n != "" {
		data.PageTitle = n
	}
	data.CanMutate, _ = c.Get("can_mutate").(bool)
	data.CanDelete = data.CanMutate
	g.attachGenericEditor(c, &data, vs, v, byType, entity, orbID)

	// The audit panel needs a DOM id unique on the page and the subgraph it
	// covers. Both are harvested from what the query already fetched rather
	// than re-queried: the detail query selects the whole declared subgraph.
	label := g.fieldLabeller(vs, v.Type)

	// Proposed-change marks. The machinery is entirely attribute-driven
	// (`data-field-orbid`, `data-field-values`, `data-field`, `.js-field-mark`
	// — see loadFieldMarks in orbital.js), so a generic page joins it by
	// emitting the same attributes; nothing about it was ever Server-specific.
	editable := make(map[string]bool, len(v.Fields))
	for _, f := range v.Fields {
		editable[f] = true
	}
	// Pretty-printing is keyed on jsonString, NOT on tableHidden: one is about
	// what the value holds, the other about where it appears. A JSON field that
	// is small enough to be a column should still render formatted on detail.
	isJSON := make(map[string]bool, len(v.JSONString))
	for _, f := range v.JSONString {
		isJSON[f] = true
	}
	for _, f := range v.Display {
		val := data.Entity[f]
		if isJSON[f] {
			val = prettyJSON(val)
		}
		data.FieldRows = append(data.FieldRows, page.FieldRow{
			Field:    f,
			Label:    label(f),
			Value:    val,
			Editable: editable[f],
			// `jsonString` only. A blob is what the value CONTAINS; tableHidden
			// is where the field may render — see UI.md on not conflating them.
			Blob: isJSON[f],
		})
	}
	data.FieldValuesJSON = rawValuesJSON(editableSubtree(v, entity))

	data.Meta = g.metaRows(vs, v, entity)
	// From data.DomID, not EditModal.DomID: the edit modal is only populated
	// when the viewer can mutate, so a readonly user got the id
	// "generic-panel-audit-" with nothing after it — unique by accident while
	// one detail view is open, and colliding the moment two are.
	data.AuditPanelID = "generic-panel-audit-" + data.DomID
	data.SubgraphOrbIDsCSV = strings.Join(subgraphOrbIDs(vs, v.Type, orbID, entity), ",")
	// ONE ordered tab strip: every edge, in the deployed schema's order. A
	// single edge renders as a record panel, a list edge as a table of rows.
	// Order comes from the schema alone — `subgraph` decides scope, never
	// layout, which is what stopped a relationship vanishing for not being
	// declared.
	//
	// A panel is rendered even when its entity is absent: "this cluster has no
	// backup configured" is a fact, and an omitted tab states nothing.
	// A DEEPER single nests inside its parent's panel, never a tab of its own —
	// that is what makes a wrapper like ClusterBackup legible. A deeper LIST
	// keeps its own tab, next to the parent it hangs off:
	// `storageControllers.storageDevices` is a table of devices, which cannot
	// nest inside a table of controllers.
	deeper := map[string][]configitems.ViewTab{}
	for _, e := range v.Relationships {
		if i := strings.Index(e.Field, "."); i >= 0 && e.IsList {
			deeper[e.Field[:i]] = append(deeper[e.Field[:i]], e)
		}
	}
	tree := configitems.PathTree(v.Relationships)
	for _, e := range v.Relationships {
		if strings.Contains(e.Field, ".") {
			continue
		}
		if e.IsList {
			data.Tabs = append(data.Tabs, g.listTab(vs, v, e, byType, entity, data, orbID, label))
		} else {
			node, _ := entity[e.Field].(map[string]any)
			box := g.inlineBox(vs, v, nodeFor(tree, e.Field), byType, node)
			data.Tabs = append(data.Tabs, page.GenericTab{
				Label: tabLabel(e.Field, label), Slug: e.Slug,
				Field: e.Field, Panel: &box,
			})
		}
		for _, d := range deeper[e.Field] {
			data.Tabs = append(data.Tabs, g.listTab(vs, v, d, byType, entity, data, orbID, label))
		}
	}

	return g.renderFragment(c, "generic-detail", "generic-detail-content", data)
}

// nodeFor finds a top-level hop in the edge tree, so a panel can render the
// singles nested under it.
func nodeFor(tree *configitems.PathNode, field string) *configitems.PathNode {
	for _, c := range tree.Children {
		if c.Field == field {
			return c
		}
	}
	return &configitems.PathNode{Field: field}
}

// listTab renders one list edge as a table of its rows.
func (g *GenericRenderer) listTab(vs configitems.ViewSet, v configitems.View, tab configitems.ViewTab, byType map[string]configitems.View, entity map[string]any, data page.GenericDetail, orbID string, label func(string) string) page.GenericTab {
	rows := rowsForTab(entity, tab.Field)
	childView := byType[tab.Type]
	childCols := childView.Columns
	stamped := make([]map[string]any, 0, len(rows))
	// Each ROW is a different entity, so the proposed-change marks key on the
	// row's own orbId — the same shape the field tables use one level down.
	rowValues := make(map[string]string, len(rows))
	for _, r := range rows {
		row := stringifyRow(r)
		for _, c := range childCols {
			row[c.Path] = stringify(columnValue(r, c))
		}
		if id, ok := r["orbId"].(string); ok && id != "" {
			rowValues[id] = rawValuesJSON(editableSubtree(childView, r))
		}
		stamped = append(stamped, row)
	}
	return page.GenericTab{
		Label:      tabLabel(tab.Field, label),
		Slug:       tab.Slug,
		Field:      tab.Field,
		IsList:     tab.IsList,
		Columns:    columnHeaders(childView.ColumnFields(), g.fieldLabeller(vs, tab.Type)),
		RefColumns: refHeaders(withoutBackReferences(vs, tabRefColumns(childView, data.RefColumnsDropped), stamped, v.Type, orbID), g.fieldLabeller(vs, tab.Type)),
		// The child type's `column:` paths, so a Server rendered inside a
		// network device's tab carries its cluster and node role exactly as it
		// does on /servers.
		ComputedColumns: g.columnHeadersFor(vs, childView.Columns),
		Rows:            stamped,
		Editable:        editableSet(childView.Fields),
		FieldValues:     rowValues,
	}
}

// attachGenericEditor wires the shared edit modal onto a generic detail page.
//
// The editor is the SAME one the bespoke pages use: one template
// (edit-modal.gohtml), one JS module (configitem-editor.js), and edit targets
// from configitems.BuildEditTargets, which stopped being per-type when its
// field list and metadata started coming from the schema. Nothing here is
// specific to a kind, which is the point — four near-identical openers in
// orbital.js are what this replaces.
//
// ROOT FIELDS ONLY for now. The detail query selects just `orbId name` for each
// relationship, so a subgraph member's own fields are not on the page and its edit
// target has no data behind it. BuildEditTargets still emits those targets and
// they are inert: with no subgraph in the tree, `changed` is false and the editor
// never builds a mutation for them. Deepening the query is what makes subgraph
// members editable here, and it is deliberately a later step.
func (g *GenericRenderer) attachGenericEditor(c echo.Context, data *page.GenericDetail, vs configitems.ViewSet, v configitems.View, byType map[string]configitems.View, entity map[string]any, orbID string) {
	if !data.CanMutate {
		return
	}
	name, _ := entity["name"].(string)

	// The root's own scalars, for deriving a subgraph member's orbId from its
	// `orbIdPattern:`. A child's pattern names a field on the entity it hangs
	// off — `{server.serviceTag}` — and this is where that value lives.
	rootValues := make(map[string]string, len(entity))
	for k, v := range entity {
		switch t := v.(type) {
		case string:
			rootValues[k] = t
		case float64:
			rootValues[k] = strconv.FormatFloat(t, 'f', -1, 64)
		}
	}

	// The tree the JSON editor renders: EDITABLE scalars only, at the same paths
	// BuildEditTargets addresses.
	//
	// Editable, not display: a field the editor shows but cannot write is an
	// unknown key on submit, and configitem-editor.js refuses the whole save
	// naming it. Display-only fields belong on the page, not in the editor.
	//
	// `version` and the provenance fields are orbital's to write and are absent
	// for the same reason — showing them invites someone to type into them.
	//
	// The member walk mirrors BuildEditTargets exactly — the members the page
	// declares editable, at their declared paths. If the two ever disagree the
	// tree shows a field no target can write, and the save silently drops it.
	editData := editableSubtree(v, entity)
	for _, m := range v.EditorMembers() {
		mv, known := byType[m.Type]
		if !known || len(mv.Fields) == 0 {
			continue
		}
		segs := strings.Split(m.Field, ".")
		raw, present := entity, true
		for _, seg := range segs {
			next, isMap := raw[seg].(map[string]any)
			if !isMap {
				present = false // absent — a first-time configure adds it by hand
				break
			}
			raw = next
		}
		if !present {
			continue
		}
		at := editData
		for _, seg := range segs[:len(segs)-1] {
			sub, _ := at[seg].(map[string]any)
			if sub == nil {
				sub = map[string]any{}
				at[seg] = sub
			}
			at = sub
		}
		leaf := segs[len(segs)-1]
		sub, _ := at[leaf].(map[string]any)
		if sub == nil {
			sub = map[string]any{}
		}
		for k, val := range editableSubtree(mv, raw) {
			sub[k] = val
		}
		at[leaf] = sub
	}

	// Editable LIST members: one writable entry per STORED row.
	//
	// Addressed by each row's own orbId, never by position — a JSON editor lets
	// a reader reorder an array, and writing by index would then send a value
	// to whichever row happened to sort there. `orbId` is in the tree for the
	// same reason: it is the row's identity, it is how the save matches an
	// entry to its target, and unlike `version` it is something a human needs
	// to see to know which member they are editing.
	//
	// Membership is NOT expressible here. Entries reflect what is stored;
	// adding one goes through create, removing one through delete.
	var listTargets []configitems.EditTarget
	for _, m := range v.EditorListMembers() {
		mv, known := byType[m.Type]
		if !known || len(mv.Fields) == 0 {
			continue
		}
		rows, _ := entity[m.Field].([]any)
		if len(rows) == 0 {
			continue
		}
		cap := g.editorMaxMembers
		if cap <= 0 {
			cap = DefaultEditorMaxMembers
		}
		shown := rows
		if len(shown) > cap {
			shown = shown[:cap]
			data.EditorOmitted = append(data.EditorOmitted, page.EditorOmission{
				Label: mv.Label, Omitted: len(rows) - cap, Of: len(rows), Setting: g.editorCapSetting,
			})
		}

		members := make([]configitems.ListMember, 0, len(shown))
		entries := make([]any, 0, len(shown))
		for _, r := range shown {
			raw, isMap := r.(map[string]any)
			if !isMap {
				continue
			}
			orbID, _ := raw["orbId"].(string)
			if orbID == "" {
				continue // cannot be addressed; see ExpandListTargets
			}
			ver := 0
			if vv, ok := raw["version"].(float64); ok {
				ver = int(vv)
			}
			members = append(members, configitems.ListMember{OrbID: orbID, Version: ver})

			entry := map[string]any{"orbId": orbID}
			for k, val := range editableSubtree(mv, raw) {
				entry[k] = val
			}
			entries = append(entries, entry)
		}
		if len(entries) == 0 {
			continue
		}
		editData[m.Field] = entries
		listTargets = append(listTargets, configitems.ExpandListTargets(
			m, g.fields.Fields, g.fields.Meta, namespaceOf(orbID), orbID, members)...)
	}

	// Re-pointable references, as selects above the JSON editor. Scoped to the
	// entity's namespace — a cross-namespace edge is not worth offering. A load
	// failure drops that one relation, never the editor.
	var relations []component.EditRelation
	for _, f := range v.EditableRefs {
		refType := v.Relations[f]
		if refType == "" {
			continue
		}
		opts, err := createOptions(c.Request().Context(), g.dgraphURL, refType, namespaceOf(orbID))
		if err != nil {
			g.logger.Warn("generic editor: load relation options", "type", v.Type, "field", f, "err", err)
			continue
		}
		cur := ""
		if m, ok := entity[f].(map[string]any); ok {
			cur, _ = m["orbId"].(string)
		}
		eopts := make([]component.EditRelationOption, 0, len(opts))
		for _, o := range opts {
			eopts = append(eopts, component.EditRelationOption{OrbID: o.OrbID, Name: o.Name})
		}
		relations = append(relations, component.EditRelation{
			Field: f, Label: g.fieldLabeller(vs, v.Type)(f), Type: refType,
			Current: cur, Options: eopts,
		})
	}

	memberLists := g.memberLists(c, vs, v, byType, entity, orbID, data)

	data.HasEditable = len(editData) > 0 || len(relations) > 0 || len(memberLists) > 0
	if !data.HasEditable {
		return
	}
	editJSON, err := json.Marshal(editData)
	if err != nil {
		g.logger.Warn("generic editor: marshal edit data", "type", v.Type, "err", err)
		return
	}

	targets := configitems.BuildEditTargets(vs, g.fields.Fields, g.fields.Meta, v.Type, orbID, namespaceOf(orbID), name, rootValues)

	// Stamp the OCC version on EVERY reachable target, not just the root.
	//
	// A target the editor can write without a version is written UNGUARDED: a
	// concurrent edit is overwritten silently instead of refused. Once subgraph
	// members became reachable here, their targets were exactly that — the
	// same failure `edit_targets_invariant_test` was written for after MVCC was
	// off for every UI edit for two and a half months and nothing noticed.
	//
	// Each child's orbId and version come from the same fetch that populated the
	// tree, so a stamped version always describes the data on the page.
	targets = stampFetchedVersions(targets, entity, orbID)
	// Appended AFTER stamping: these already carry the version from the row
	// they were built from, and stampFetchedVersions walks single-cardinality
	// paths only — it would find a list at `racks` and stop.
	targets = append(targets, listTargets...)
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		g.logger.Warn("generic editor: marshal edit targets", "type", v.Type, "err", err)
		return
	}

	version := 0
	if vv, ok := entity["version"].(float64); ok {
		version = int(vv)
	}
	data.EditModal = component.EditModal{
		EditorUnavailable: editorUnavailableReason(g.fields.State()),
		CapNotice:         editorCapNotice(data.EditorOmitted),
		Prefix:            "generic",
		Title:             "Edit " + v.Type + ": " + name,
		DomID:             SafeDomID(orbID),
		OrbID:             orbID,
		Version:           version,
		CurrentUser:       actorFromContext(c),
		Typename:          v.Type,
		ViewsHash:         g.fields.ViewsHash(),
		Relations:         relations,
		MemberLists:       memberLists,
		EditDataJSON:      template.JS(editJSON),
		EditTargetsJSON:   template.JS(targetsJSON),
	}
}

// memberLists are the editable lists the modal shows row by row: their rows'
// re-pointable edges, and for a type with no page of its own, adding and
// deleting rows. A list with neither is left to the JSON editor alone.
func (g *GenericRenderer) memberLists(c echo.Context, vs configitems.ViewSet, v configitems.View, byType map[string]configitems.View, entity map[string]any, orbID string, data *page.GenericDetail) []component.EditMemberList {
	var out []component.EditMemberList
	ns := namespaceOf(orbID)
	for _, m := range v.EditorListMembers() {
		if strings.Contains(m.Field, ".") {
			continue
		}
		mv, known := byType[m.Type]
		if !known {
			continue
		}
		owned := mv.Slug == "" && !mv.IsInterface
		ml := component.EditMemberList{
			Field: m.Field, Label: g.fieldLabeller(vs, v.Type)(m.Field), RowKind: m.Type,
			PreviewURL: "/" + data.ListSlug + "/" + url.PathEscape(orbID) + "/delete-preview",
		}
		// Delete is offered only where Add is. A row the form cannot create, such
		// as a port whose identity depends on which owner it has, comes from
		// elsewhere, so the form edits it but does not manage its membership.
		if owned {
			row, err := repeatingRowForm(c.Request().Context(), g.dgraphURL, m, g.fieldLabeller(vs, v.Type), byType,
				func(t string) func(string) string { return g.fieldLabeller(vs, t) }, g.fields.Meta)
			switch {
			case err != nil:
				// The relation options failed to load; the type is still creatable here.
				g.logger.Warn("generic editor: no add rows for list member", "type", v.Type, "field", m.Field, "err", err)
				ml.CanRemove = true
			case row != nil && fillParentPlaceholders(row, entity):
				ml.CanAdd, ml.CanRemove = true, true
				data.MemberAddForms = append(data.MemberAddForms, page.AddMemberForm{Row: *row})
			}
		}

		rels := g.rowRelationChoices(c, vs, m, mv, ns)
		rows, _ := entity[m.Field].([]any)
		cap := g.editorMaxMembers
		if cap <= 0 {
			cap = DefaultEditorMaxMembers
		}
		if len(rows) > cap {
			rows = rows[:cap]
		}
		for _, r := range rows {
			raw, _ := r.(map[string]any)
			rowID, _ := raw["orbId"].(string)
			if rowID == "" {
				continue
			}
			row := component.EditMemberRow{OrbID: rowID}
			row.Name, _ = raw["name"].(string)
			if vv, ok := raw["version"].(float64); ok {
				row.Version = int(vv)
			}
			for _, rel := range rels {
				cur := ""
				if ref, ok := raw[rel.Field].(map[string]any); ok {
					cur, _ = ref["orbId"].(string)
				}
				rel.Current = cur
				row.Relations = append(row.Relations, rel)
			}
			ml.Rows = append(ml.Rows, row)
		}
		if ml.CanAdd || ml.CanRemove || len(rels) > 0 {
			out = append(out, ml)
		}
	}
	return out
}

// rowRelationChoices are list member m's editable single references, with the
// existing nodes in ns to choose from. The edge back to the parent is identity,
// never offered. A load failure drops that reference, never the editor.
func (g *GenericRenderer) rowRelationChoices(c echo.Context, vs configitems.ViewSet, m configitems.ViewTab, mv configitems.View, ns string) []component.EditRowRelation {
	var out []component.EditRowRelation
	info := g.fields.Meta(m.Type)
	for _, f := range mv.EditableRefs {
		refType := mv.Relations[f]
		if refType == "" || f == m.ParentEdge {
			continue
		}
		opts, err := createOptions(c.Request().Context(), g.dgraphURL, refType, ns)
		if err != nil {
			g.logger.Warn("generic editor: load row relation options", "type", m.Type, "field", f, "err", err)
			continue
		}
		eopts := make([]component.EditRelationOption, 0, len(opts))
		for _, o := range opts {
			eopts = append(eopts, component.EditRelationOption{OrbID: o.OrbID, Name: o.Name})
		}
		required := false
		for _, fi := range info.Fields {
			if fi.Name == f && fi.NonNull {
				required = true
			}
		}
		out = append(out, component.EditRowRelation{
			Required: required,
			EditRelation: component.EditRelation{
				Field: f, Label: g.fieldLabeller(vs, m.Type)(f), Type: refType, Options: eopts,
			},
		})
	}
	return out
}

// fillParentPlaceholders writes the existing parent's values into a row's
// orbId template. False when the parent lacks one, leaving no derivable identity.
func fillParentPlaceholders(row *page.CreateUnitRepeating, entity map[string]any) bool {
	for _, seg := range strings.Split(row.OrbIDTemplate, "{parent.")[1:] {
		f, _, _ := strings.Cut(seg, "}")
		val, _ := stringify(entity[f]).(string)
		if val == "" {
			return false
		}
		row.OrbIDTemplate = strings.ReplaceAll(row.OrbIDTemplate, "{parent."+f+"}", val)
	}
	return true
}

// stampFetchedVersions applies the OCC version of every entity the detail query
// fetched — the root, its subgraph members, and a wrapper's grandchildren.
//
// It also OVERRIDES each target's derived orbId with the real one where the
// fetch found it. BuildEditTargets derives subgraph-member orbIds from a naming
// convention (`<ns>:<parent>-<suffix>`) because a child may not exist yet; when
// it does exist, the stored id is authoritative and a derived one that differs
// would upsert a phantom entity instead of editing the real one.
func stampFetchedVersions(targets []configitems.EditTarget, entity map[string]any, rootOrbID string) []configitems.EditTarget {
	stamp := func(ts []configitems.EditTarget, kind string, raw map[string]any) []configitems.EditTarget {
		orbID, _ := raw["orbId"].(string)
		if orbID == "" {
			return ts
		}
		if kind != "" {
			ts = configitems.OverrideEditTargetOrbID(ts, kind, orbID)
		}
		if vv, ok := raw["version"].(float64); ok {
			ts = configitems.StampEditTargetVersion(ts, orbID, int(vv))
		}
		return ts
	}

	targets = stamp(targets, "", entity)
	if vv, ok := entity["version"].(float64); ok {
		targets = configitems.StampEditTargetVersion(targets, rootOrbID, int(vv))
	}
	for _, t := range targets {
		if len(t.Path) == 0 {
			continue
		}
		raw := entity
		ok := true
		for _, seg := range t.Path {
			next, isMap := raw[seg].(map[string]any)
			if !isMap {
				ok = false
				break
			}
			raw = next
		}
		if ok {
			targets = stamp(targets, t.Kind, raw)
		}
	}
	return targets
}

// editableSubtree picks an entity's EDITABLE scalars out of what was fetched.
func editableSubtree(v configitems.View, raw map[string]any) map[string]any {
	// A `jsonString` field is PARSED into the tree the editor renders.
	//
	// It is declared `String` and holds a JSON document, so copied raw it
	// reaches the editor as one line of escaped quotes — technically editable,
	// practically not. The bespoke DataCenter handler unmarshalled it for
	// exactly this reason and the generic renderer dropped the behaviour
	// silently, because `valueForMutation` in configitem-editor.js re-stringifies
	// on submit whether the value arrived as a string or a tree. Nothing broke;
	// the field just became unusable.
	//
	// Unparseable values pass through as the raw string. The field is annotated
	// as holding JSON, and if it does not, showing what is actually stored is
	// how someone finds that out.
	isJSON := make(map[string]bool, len(v.JSONString))
	for _, f := range v.JSONString {
		isJSON[f] = true
	}
	out := make(map[string]any, len(v.Fields))
	for _, f := range v.Fields {
		val, ok := raw[f]
		if !ok || val == nil {
			// An unset field is still EDITABLE, so it belongs in the tree as
			// an explicit null.
			//
			// Omitting it meant the editor showed only fields that already had
			// a value: every seeded ServerMaintenance is `{"enabled": false}`,
			// so scheduling a window required typing `windowStart` by hand,
			// guessing the name and the format, with nothing on the page
			// saying the field exists. That is general — it applies to every
			// nullable field on every type, not just maintenance.
			//
			// Safe against the field-CLEARING contract, which is the thing to
			// be careful of here: configitem-editor.js treats null as empty in
			// BOTH directions. `removePayload` emits a `remove` only when a
			// field was non-empty at open and is empty now, so a null that was
			// null at open can never produce one; `scalarPayload` skips empty
			// values, so an untouched null is never sent in `set`. A key the
			// user leaves alone is therefore a no-op, which is what makes
			// showing it free.
			out[f] = nil
			continue
		}
		if isJSON[f] {
			if s, isStr := val.(string); isStr && s != "" {
				var parsed any
				if err := json.Unmarshal([]byte(s), &parsed); err == nil {
					val = parsed
				}
			}
		}
		out[f] = val
	}
	return out
}

// namespaceOf returns the namespace half of an orbId (`<namespace>:<key>`).
// Subgraph-member orbIds are derived as `<namespace>:<parentName>-<suffix>`, so the
// editor needs it to address a child that does not exist yet.
func namespaceOf(orbID string) string {
	if i := strings.Index(orbID, ":"); i > 0 {
		return orbID[:i]
	}
	return ""
}

// tabRefColumns returns a tab's reference columns, or none when the retry
// dropped them — headers over cells that can never fill read as missing data
// rather than as an omission.
func tabRefColumns(v configitems.View, dropped bool) []configitems.ViewRefColumn {
	if dropped {
		return nil
	}
	return v.RefColumns
}

// Fallback serves /{slug} and /{slug}/{id} for paths no other route claimed.
//
// Registered with Echo's RouteNotFound rather than as `/:slug` routes, and that
// is not a detail. A param route at the ROOT makes Echo answer 405 for requests
// that should be 404: the param node matches the path, the method does not, and
// unrelated assertions about routes that do not exist start failing. As a
// fallback the generic renderer cannot affect any real route's resolution at
// all — "a static page always wins" becomes structural instead of a consequence
// of registration order.
func (g *GenericRenderer) Fallback(c echo.Context) error {
	p := strings.Trim(c.Request().URL.Path, "/")
	if base := strings.Trim(g.basePath, "/"); base != "" {
		p = strings.TrimPrefix(strings.TrimPrefix(p, base), "/")
	}
	if p == "" {
		return echo.NewHTTPError(http.StatusNotFound, "not found")
	}
	parts := strings.SplitN(p, "/", 4)
	method := c.Request().Method
	switch {
	case method == http.MethodDelete && len(parts) == 2 && g.deleteExec != nil:
		c.SetParamNames("slug", "orbId")
		c.SetParamValues(parts[0], parts[1])
		return g.deleteExec(c)
	case method != http.MethodGet:
		// Only GET renders a page; anything else on an unmatched path is a
		// 404, as it was before.
		return echo.NewHTTPError(http.StatusNotFound, "not found")
	case len(parts) == 1:
		c.SetParamNames("slug")
		c.SetParamValues(parts[0])
		return g.List(c)
	case len(parts) == 2:
		c.SetParamNames("slug", "orbId")
		c.SetParamValues(parts[0], parts[1])
		return g.Detail(c)
	case len(parts) == 3 && parts[2] == "delete-preview" && g.deletePreview != nil:
		c.SetParamNames("slug", "orbId")
		c.SetParamValues(parts[0], parts[1])
		return g.deletePreview(c)
	default:
		return echo.NewHTTPError(http.StatusNotFound, "not found")
	}
}

// metaRows builds the provenance box: one row per ConfigItem interface field,
// in the view's declared order, with the label and the local-time decision
// already made.
// fieldLabeller returns a label function for a type, from the labels the VIEW
// resolved — declared where there is a declaration, raw otherwise.
//
// Read off the view rather than re-derived from the schema, because an
// integrator rendering their own table gets exactly this list from
// the views config and orbital must not be quietly using a second one.
func (g *GenericRenderer) fieldLabeller(views configitems.ViewSet, typeName string) func(string) string {
	return views.Of(typeName).Labeller()
}

func (g *GenericRenderer) metaRows(vs configitems.ViewSet, v configitems.View, entity map[string]any) []page.MetaRow {
	kinds := map[string]string{}
	for _, f := range g.fields.Meta(v.Type).Fields {
		kinds[f.Name] = f.TypeName
	}
	// The SAME labeller the field table and every column header uses, so there
	// is one label mechanism rather than two. This function had its own Go map
	// of overrides ({"orbId": "Orb ID"}) that duplicated the `label:`
	// annotation — the annotation now carries it, on ConfigItem.orbId.
	label := g.fieldLabeller(vs, v.Type)
	rows := make([]page.MetaRow, 0, len(v.Meta))
	for _, f := range v.Meta {
		// %v, not a string assertion: `version` is an Int and comes back as a
		// number, and asserting would have rendered it blank.
		val := ""
		if sv := stringify(entity[f]); sv != nil {
			val = fmt.Sprintf("%v", sv)
		}
		rows = append(rows, page.MetaRow{
			Label:       label(f),
			Value:       val,
			IsTimestamp: kinds[f] == "DateTime",
		})
	}
	return rows
}

// inlineHop reports whether a top-level hop of the subgraph renders as a box:
// a declared single member, or an undeclared single hop holding declared single
// members (a wrapper the dev did not list on its own).
func inlineHop(n *configitems.PathNode) bool {
	if n.Member != nil {
		return !n.Member.IsList
	}
	for _, c := range n.Children {
		if c.Member != nil && !c.Member.IsList {
			return true
		}
	}
	return false
}

// inlineBox renders one single member inline: its own display fields, plus a
// nested box per single member declared one hop below it.
func (g *GenericRenderer) inlineBox(views configitems.ViewSet, parent configitems.View, n *configitems.PathNode, byType map[string]configitems.View, node map[string]any) page.GenericInline {
	cv := byType[parent.Relations[n.Field]]
	box := g.inlineFields(views, cv, n.Field, node)
	for _, c := range n.Children {
		if c.Member == nil || c.Member.IsList {
			continue
		}
		var child map[string]any
		if node != nil {
			child, _ = node[c.Field].(map[string]any)
		}
		// A sub-kind that was never configured is shown as such rather than
		// omitted: "no velero backup" and "velero backup disabled" are
		// different answers, and an absent row gives neither.
		box.Children = append(box.Children, g.inlineFields(views, byType[c.Member.Type], c.Field, child))
	}
	return box
}

// inlineFields is one box's own rows. A nil node is an absent member: the box
// keeps its label and shows nothing else.
func (g *GenericRenderer) inlineFields(views configitems.ViewSet, cv configitems.View, field string, node map[string]any) page.GenericInline {
	box := page.GenericInline{Label: cv.Labeller()(field), Slug: cv.Slug}
	if node == nil {
		return box
	}
	box.OrbID, _ = node["orbId"].(string)
	box.Name, _ = node["name"].(string)
	box.FieldValuesJSON = rawValuesJSON(editableSubtree(cv, node))
	label := g.fieldLabeller(views, cv.Type)
	editable := make(map[string]bool, len(cv.Fields))
	for _, f := range cv.Fields {
		editable[f] = true
	}
	isJSON := make(map[string]bool, len(cv.JSONString))
	for _, f := range cv.JSONString {
		isJSON[f] = true
	}
	for _, f := range cv.Display {
		val := ""
		raw := node[f]
		if isJSON[f] {
			raw = prettyJSON(raw)
		}
		if sv := stringify(raw); sv != nil {
			val = fmt.Sprintf("%v", sv)
		}
		row := page.MetaRow{Label: label(f), Value: val, Blob: isJSON[f]}
		if editable[f] {
			row.Field = f
		}
		box.Fields = append(box.Fields, row)
	}
	return box
}

// listColumns is the scalar column list for a list page: the view's own column
// fields, then any an implementation adds. Implementation order is the schema's,
// so the columns do not reshuffle between requests.
//
// ⚠️ `columns` must be the implementation's COLUMN fields, not its Display —
// those differ by exactly `tableHidden`, and taking Display let a field declared
// detail-only come back through the union onto the interface's list page.
func listColumns(v configitems.View, columns func(string) []string) []string {
	cols := v.ColumnFields()
	seen := map[string]bool{}
	for _, f := range cols {
		seen[f] = true
	}
	for _, impl := range v.Implementations {
		for _, f := range columns(impl) {
			if !seen[f] {
				seen[f] = true
				cols = append(cols, f)
			}
		}
	}
	// Re-apply the pin to the UNION. An implementation-only field can be
	// pinned — `clusterType` is EKSA's and the cluster pin names it third —
	// but the interface's own Display cannot contain it, so ordering before
	// the union left it appended at the end, in a position the schema
	// explicitly said it should not be in.
	return configitems.ApplyOrder(cols, v.Order)
}

// withoutBackReferences drops a relationship table's column that points back at
// the entity whose page this is.
//
// A cluster's Nodes table carried a `cluster` column reading the same name on
// every row, and its Workload Clusters table a `managementCluster` column doing
// the same — you arrived by clicking that entity, so the column is guaranteed
// to name it. Pure width, and on the workload table it was part of what pushed
// 13 columns past the container.
//
// Two conditions, both required. The type must match — the column's target is
// this page's type, or an interface it implements — AND every row must actually
// point back here. The second is what makes this safe: a type CAN hold two
// references to the same kind, and only one of them is the edge you traversed.
// Confirming against the data means a column carrying anything real is kept,
// without needing @hasInverse (which introspection cannot see anyway).
func withoutBackReferences(views configitems.ViewSet, refs []configitems.ViewRefColumn, rows []map[string]any, parentType, parentOrbID string) []configitems.ViewRefColumn {
	if len(refs) == 0 || len(rows) == 0 {
		return refs
	}
	parentIs := map[string]bool{parentType: true}
	for _, in := range views.Implements(parentType) {
		parentIs[in] = true
	}
	out := make([]configitems.ViewRefColumn, 0, len(refs))
	for _, rc := range refs {
		if !parentIs[rc.Type] || !allPointBackTo(rows, rc.Field, parentOrbID) {
			out = append(out, rc)
		}
	}
	return out
}

// allPointBackTo reports whether every row's `field` reference is the parent.
//
// A row missing the field entirely does NOT count as pointing back: an absent
// value is information (this node has no such link), and hiding the column
// would hide it.
func allPointBackTo(rows []map[string]any, field, parentOrbID string) bool {
	for _, r := range rows {
		ref, ok := r[field].(map[string]any)
		if !ok {
			return false
		}
		if id, _ := ref["orbId"].(string); id != parentOrbID {
			return false
		}
	}
	return true
}

// rawValuesJSON encodes current values for the proposed-change marks.
//
// RAW, not rendered: a mark is suppressed when the proposed value already
// equals the current one, and comparing a proposed `5` against the string "5"
// the table renders would be a guess.
func rawValuesJSON(values map[string]any) string {
	b, err := json.Marshal(values)
	if err != nil {
		// A mark is never worth failing a page for. An empty object means
		// "nothing to compare against", so every proposal shows — which is the
		// safe direction: over-reporting a pending change is recoverable,
		// hiding one is not.
		return "{}"
	}
	return string(b)
}

// columnHeaders pairs each field with its label.
func columnHeaders(fields []string, label func(string) string) []page.ColumnHeader {
	out := make([]page.ColumnHeader, 0, len(fields))
	for _, f := range fields {
		out = append(out, page.ColumnHeader{Field: f, Label: label(f)})
	}
	return out
}

// refHeaders does the same for link columns.
func refHeaders(refs []configitems.ViewRefColumn, label func(string) string) []page.RefHeader {
	out := make([]page.RefHeader, 0, len(refs))
	for _, rc := range refs {
		out = append(out, page.RefHeader{Field: rc.Field, Label: label(rc.Field), Slug: rc.Slug})
	}
	return out
}

// prettyJSON re-indents a jsonString value for display, leaving anything that
// does not parse exactly as it is.
//
// Unparseable is NOT an error to swallow: the field is annotated as holding
// JSON, and if it does not, showing the raw value is how someone finds that
// out. Reformatting is a display concern only — the editor and the API see the
// stored string untouched.
func prettyJSON(v any) any {
	raw, ok := v.(string)
	if !ok || raw == "" {
		return v
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return v
	}
	out, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return v
	}
	return string(out)
}

// naturalKeyOf reduces an orbId to its NATURAL KEY — the term CLAUDE.md and
// DGRAPH.md already use for this part of the id, so the code says what the docs
// say. The namespace prefix and this view's kind token are removed.
//
//	colo:server-GD206G4 (kind "server")  →  GD206G4
//
// Only ever a LABEL for a row that has no name. Never an identifier — orbId is
// that, and this is lossy on purpose. Returns the orbId unchanged when it does
// not follow the convention, which is honest: a key that is not derivable
// should read as the raw id rather than as a confident wrong answer.
func naturalKeyOf(orbID, kind string) string {
	key := orbID
	if _, after, ok := strings.Cut(orbID, ":"); ok {
		key = after
	}
	if kind != "" {
		if rest, ok := strings.CutPrefix(key, kind+"-"); ok {
			key = rest
		}
	}
	if key == "" {
		return orbID
	}
	return key
}

// editorCapNotice renders the omission notice, or "" when nothing was capped.
//
// Names the SETTING, not just the number: a reader who finds the member they
// wanted is missing needs to know which knob returns it, and searching for a
// count finds nothing.
func editorCapNotice(oms []page.EditorOmission) string {
	if len(oms) == 0 {
		return ""
	}
	parts := make([]string, 0, len(oms))
	for _, o := range oms {
		parts = append(parts, fmt.Sprintf("%d of %d %s", o.Omitted, o.Of, o.Label))
	}
	setting := oms[0].Setting
	if setting == "" {
		setting = "the editor member cap"
	}
	return "Not editable here: " + strings.Join(parts, "; ") +
		" — raise " + setting + " to edit more. Every member is still listed on the page."
}
