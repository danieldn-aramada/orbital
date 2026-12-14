//go:build integration

package handler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/armada/orbital/ent/user"
	"github.com/armada/orbital/internal/approval"
	"github.com/labstack/echo/v4"
)

// Clearing fields through a change request. A link (a cable, a rack) used to be
// read without a sub-selection, so the merge either failed or reported itself
// merged having written nothing.

const (
	clearSwitch = "cr-engine:networkdevice-SWCLEAR"
	clearPort   = "cr-engine:networkinterface-AAA-NIC.Slot.1-1"
)

// cablePort cables a port on crServerA to a switch, and removes both afterwards.
func cablePort(t *testing.T) {
	t.Helper()
	crGQL(t, `mutation($d:[AddNetworkDeviceInput!]!){ addNetworkDevice(input:$d, upsert:true){ numUids } }`,
		map[string]any{"d": []any{map[string]any{
			"namespace": crNS, "orbId": clearSwitch, "name": "sw-clear", "serialNumber": "SWCLEAR", "version": 1,
			"dataCenter": map[string]any{"orbId": crDC},
		}}})
	crGQL(t, `mutation($p:[AddNetworkInterfaceInput!]!){ addNetworkInterface(input:$p, upsert:true){ numUids } }`,
		map[string]any{"p": []any{map[string]any{
			"namespace": crNS, "orbId": clearPort, "name": "NIC.Slot.1-1", "version": 1,
			"server":                     map[string]any{"orbId": crServerA},
			"connectedNetworkDevice":     map[string]any{"orbId": clearSwitch},
			"connectedNetworkDevicePort": "ge-0/0/7",
		}}})
	t.Cleanup(func() {
		deleteEntity(t, "NetworkInterface", clearPort)
		deleteEntity(t, "NetworkDevice", clearSwitch)
	})
}

// mergeOne opens a change request for one item and merges it. With no approval
// policy the request needs no approvals.
func mergeOne(t *testing.T, f *crFixture, item approval.ChangeItem) error {
	t.Helper()
	cr := f.open(t, item)
	_, err := f.crh.Merge(context.Background(), cr.ID, author, user.RoleDev, false, "")
	return err
}

func TestCRMerge_ClearsALink(t *testing.T) {
	f := newCRFixture(t)
	cablePort(t)

	if err := mergeOne(t, f, approval.ChangeItem{OrbID: clearPort, Op: approval.OpUpdate,
		Clear: []string{"connectedNetworkDevice", "connectedNetworkDevicePort"}}); err != nil {
		t.Fatalf("merge: %v", err)
	}

	n, _ := crQuery(t, `query($o:String!){ n: getNetworkInterface(orbId:$o){ version connectedNetworkDevicePort connectedNetworkDevice { orbId } } }`,
		map[string]any{"o": clearPort})["n"].(map[string]any)
	if n["connectedNetworkDevice"] != nil {
		t.Errorf("connectedNetworkDevice = %v after the merge, want it removed", n["connectedNetworkDevice"])
	}
	if n["connectedNetworkDevicePort"] != nil {
		t.Errorf("connectedNetworkDevicePort = %v after the merge, want it removed", n["connectedNetworkDevicePort"])
	}
	if v, _ := n["version"].(float64); v != 2 {
		t.Errorf("version = %v, want 2: the merge did not write", n["version"])
	}
}

// Server requires dataCenter, so the old fallback to a create was refused
// outright and the merge returned a 500.
func TestCRMerge_ClearsALinkOnATypeWithRequiredFields(t *testing.T) {
	f := newCRFixture(t)
	crGQL(t, `mutation($o:String!, $s:ServerPatch!){ updateServer(input:{filter:{orbId:{eq:$o}}, set:$s}){ numUids } }`,
		map[string]any{"o": crServerA, "s": map[string]any{"rack": map[string]any{"orbId": crRack}}})

	if err := mergeOne(t, f, approval.ChangeItem{OrbID: crServerA, Op: approval.OpUpdate, Clear: []string{"rack"}}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if rack := getServer(t, crServerA, "rack { orbId }")["rack"]; rack != nil {
		t.Errorf("rack = %v after the merge, want it removed", rack)
	}
}

func TestCRMerge_ClearsAPlainField(t *testing.T) {
	f := newCRFixture(t)
	if err := mergeOne(t, f, approval.ChangeItem{OrbID: crServerA, Op: approval.OpUpdate, Clear: []string{"hostname"}}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if h := getServer(t, crServerA, "hostname")["hostname"]; h != nil {
		t.Errorf("hostname = %v after the merge, want it removed", h)
	}
}

// An update is not a create: if the record is gone by merge time, the merge
// fails rather than recreating it.
func TestCRMerge_UpdateOfADeletedRecordDoesNotRecreateIt(t *testing.T) {
	f := newCRFixture(t)
	const gone = "cr-engine:server-GONE"
	crGQL(t, `mutation($s:[AddServerInput!]!){ addServer(input:$s, upsert:true){ numUids } }`,
		map[string]any{"s": []any{map[string]any{
			"namespace": crNS, "orbId": gone, "version": 1, "hostname": "gone",
			"dataCenter": map[string]any{"orbId": crDC},
		}}})
	t.Cleanup(func() { deleteEntity(t, "Server", gone) })

	cr := f.open(t, approval.ChangeItem{OrbID: gone, Op: approval.OpUpdate, Set: map[string]any{"hostname": "renamed"}})
	deleteEntity(t, "Server", gone)

	if _, err := f.crh.Merge(context.Background(), cr.ID, author, user.RoleDev, false, ""); err == nil {
		t.Error("merge succeeded on an update whose record was deleted")
	}
	if exists(t, "Server", gone) {
		t.Error("the merge recreated a record it was only meant to update")
	}
}

// The merge's audit entry, read through GET /api/v1/audit-log, names the link it removed.
func TestCRMerge_ClearedLinkIsInTheAuditLog(t *testing.T) {
	f := newCRFixture(t)
	cablePort(t)
	if err := mergeOne(t, f, approval.ChangeItem{OrbID: clearPort, Op: approval.OpUpdate,
		Clear: []string{"connectedNetworkDevice"}}); err != nil {
		t.Fatalf("merge: %v", err)
	}

	evh := NewEventHandler(f.db, slog.Default(), "")
	var removed any
	deadline := time.Now().Add(5 * time.Second)
	for removed == nil && time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/audit-log?orbId="+clearPort+"&operation=updateNetworkInterface", nil)
		rec := httptest.NewRecorder()
		if err := evh.List(echo.New().NewContext(req, rec)); err != nil {
			t.Fatalf("GET /api/v1/audit-log: %v", err)
		}
		var resp auditLogResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body.String())
		}
		for _, ev := range resp.Events {
			var d struct {
				Variables struct {
					Remove map[string]any `json:"remove"`
				} `json:"variables"`
			}
			_ = json.Unmarshal(ev.Details, &d)
			if r, ok := d.Variables.Remove["connectedNetworkDevice"].(map[string]any); ok {
				removed = r["orbId"]
			}
		}
		if removed == nil {
			time.Sleep(100 * time.Millisecond) // the audit row is written asynchronously
		}
	}
	if removed != clearSwitch {
		t.Errorf("audit entry's removed link = %v, want %s", removed, clearSwitch)
	}
}
