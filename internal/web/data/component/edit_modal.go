package component

import "html/template"

// EditModal is the render context for the single shared edit-modal template
// (web/templates/shared/components/edit-modal.gohtml).
//
// Until 2026-09-23 there were four near-identical templates — one per parent
// ConfigItem family — differing only in an id prefix, a title, a reload target
// and one or two extra data attributes. That copy was the tax UI.md warns about
// on every new parent family ("a 5-file copy"), and it had already produced two
// defects: the network-device modal used `networkdevice` for the modal id and
// `network-device` for every inner id, and the data-center modal was alone in
// carrying no reload target at all.
//
// (This type replaced an unrelated, unreferenced EditModal that belonged to the
// hand-written create/delete forms deleted in the same pass.)
type EditModal struct {
	// Prefix namespaces every id and data attribute this modal owns:
	// "srv", "dc", "cluster", "network-device". It MUST match the prefix the
	// opener in orbital.js keys on (`edit-modal-<prefix>-<domID>`) and the one
	// initConfigItemEditor looks for on the inner elements — they were allowed
	// to disagree once, and nothing caught it.
	Prefix string

	// Title is the modal-card heading, e.g. "Edit Server".
	Title string

	DomID string
	// EditorUnavailable, when non-empty, replaces the JSON editor with a stated
	// reason and hides Save.
	//
	// The field list is derived from the DEPLOYED schema, so when DGraph cannot
	// be reached orbital does not know what is editable. Rendering the editor
	// anyway would show an EMPTY tree, which reads as "this entity has no
	// editable fields" — a different and misleading claim from "orbital cannot
	// see the schema", and one a user would act on by assuming the data is gone.
	EditorUnavailable string

	// CapNotice, when non-empty, says how many members of an editable list the
	// editor left out and which setting decides it.
	//
	// STATED, never silent — an editor showing 20 of 50 members and saying
	// nothing reads as the complete set, and the member someone came to fix is
	// as likely to be in the 30 as the 20. The omitted members are still SHOWN
	// by the page's read-only tab; only writing them is capped.
	CapNotice string

	OrbID       string
	Version     int
	CurrentUser string

	// ReloadURL is a BARE path (no BasePath — JS prepends it, per UI.md's URL
	// construction rule). Empty means the page provides no post-save reload.
	ReloadURL    string
	ReloadTarget string

	// Typename is set for the polymorphic families (cluster, network device)
	// where the concrete type cannot be inferred from the prefix.
	Typename string

	// Idrac* are the Server family's subgraph member, carried so the editor can
	// version-guard it alongside the parent.
	IdracOrbID   string
	IdracVersion int

	// ViewsHash identifies the views document this tree was built from.
	//
	// The editor sends it back on every mutation, and the GraphQL proxy refuses
	// the save if the views have moved since. That is not belt-and-braces: a
	// member dropped from a view while a modal sat open is read as "the user
	// cleared this", because configitem-editor.js decides a field was cleared by
	// diffing the open-time snapshot against the edited tree — so the save emits
	// a `remove` for an entity nobody touched.
	//
	// The entity-version pre-flight is the same move one level down; this is it
	// applied to the SHAPE of the tree rather than its contents.
	ViewsHash string

	// Relations are re-pointable edges, rendered as selects above the JSON
	// editor. Deliberately not in EditDataJSON — that tree holds scalars.
	Relations []EditRelation

	// MemberLists are the editable lists whose rows have edges to choose, or
	// that are added to and deleted from here.
	MemberLists []EditMemberList

	EditDataJSON    template.JS
	EditTargetsJSON template.JS
}

// EditRelation is one re-pointable edge. Current is empty when unset.
type EditRelation struct {
	Field   string
	Label   string
	Type    string
	Current string
	Options []EditRelationOption
}

// EditMemberList is one editable list in the modal. Rows of a type with no page
// of its own are also added (CanAdd) and deleted (CanRemove) here, when the form
// can create them.
type EditMemberList struct {
	Field   string
	Label   string
	RowKind string
	// PayloadField is RowKind's update payload field, for saving a row whose
	// only change is a link and which so has no target in the JSON tree.
	PayloadField string
	CanAdd       bool
	CanRemove    bool
	// PreviewURL is the parent page's delete preview, which takes ?member= to
	// name what deleting one row removes.
	PreviewURL string
	Rows       []EditMemberRow
}

// EditMemberRow is one stored row and its re-pointable edges.
type EditMemberRow struct {
	OrbID     string
	Name      string
	Version   int
	Relations []EditRowRelation
}

// EditRowRelation is a row's re-pointable edge, saved on that row's own
// update. Required edges offer no "none".
type EditRowRelation struct {
	Required bool
	EditRelation
}

// EditRelationOption duplicates page.CreateOption because page imports
// component, not the reverse.
type EditRelationOption struct {
	OrbID string
	Name  string
}
