package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
)

// seedItem releases one plain pool item via the GM handler and returns its id.
func seedItem(t *testing.T, gm *handler) string {
	t.Helper()
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath,
		`{"client_ulid":"SEED","items":[{"ref":{"game_id":"Weapons:1"},"name":"Longsword","qty":1}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed release = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var res releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	return res.Items[0].ID
}

func itemPath(id string) string { return "/api/party/parties/41/items/" + id }

func TestUpdateItem_HappyPath(t *testing.T) {
	mem := newMem()
	gm := newHandlerMem(t, true, 0, mem)
	id := seedItem(t, gm)

	rec := do(t, partyRoutes(gm), http.MethodPatch, itemPath(id),
		`{"owner":"CHARACTER#7","status":"assigned","note":"to the fighter"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var it model.Item
	if err := json.Unmarshal(rec.Body.Bytes(), &it); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if it.Owner != "CHARACTER#7" || it.Status != model.StatusAssigned {
		t.Fatalf("fields not applied: %+v", it)
	}
	// released + assigned + status:assigned, note on the first (assigned) new event.
	if len(it.History) != 3 {
		t.Fatalf("history = %d events, want 3: %+v", len(it.History), it.History)
	}
	if it.History[1].Kind != "assigned" || it.History[1].Note != "to the fighter" {
		t.Fatalf("assigned event wrong: %+v", it.History[1])
	}
	if it.History[2].Kind != "status:assigned" {
		t.Fatalf("status event wrong: %+v", it.History[2])
	}
}

func TestUpdateItem_UnknownItemIs404(t *testing.T) {
	gm := newHandlerMem(t, true, 0, newMem())
	rec := do(t, partyRoutes(gm), http.MethodPatch, itemPath("NOPE"), `{"for_sale":true}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown item = %d, want 404; body=%s", rec.Code, rec.Body)
	}
}

func TestUpdateItem_NonGMIs403(t *testing.T) {
	player := newHandlerMem(t, false, 0, newMem())
	rec := do(t, partyRoutes(player), http.MethodPatch, itemPath("x"), `{"for_sale":true}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-GM patch = %d, want 403; body=%s", rec.Code, rec.Body)
	}
}

func TestUpdateItem_InvalidStatusIs400(t *testing.T) {
	mem := newMem()
	gm := newHandlerMem(t, true, 0, mem)
	id := seedItem(t, gm)
	rec := do(t, partyRoutes(gm), http.MethodPatch, itemPath(id), `{"status":"lost"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d, want 400; body=%s", rec.Code, rec.Body)
	}
}
