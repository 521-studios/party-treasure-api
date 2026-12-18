package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const settingsPath = "/api/party/parties/41/settings"

func getSettings(t *testing.T, h *handler) model.Party {
	t.Helper()
	rec := do(t, partyRoutes(h), http.MethodGet, settingsPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings = %d; body=%s", rec.Code, rec.Body)
	}
	var p model.Party
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSettings_DefaultsBeforeAnySave(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	if got := getSettings(t, gm); got != (model.Party{GameID: "41", DefaultSalePercent: 50, SaleProceeds: model.ProceedsOwner, CoinRule: model.CoinFungible}) {
		t.Fatalf("defaults = %+v", got)
	}
}

func TestSettings_PatchSavesOnlyWhatWasSentAndReleasesUseIt(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	router := partyRoutes(gm)
	if rec := do(t, router, http.MethodPatch, settingsPath, `{"default_sale_percent":30}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPatch, settingsPath, `{"sale_proceeds":"pool"}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d; body=%s", rec.Code, rec.Body)
	}
	if got := getSettings(t, gm); got.DefaultSalePercent != 30 || got.SaleProceeds != model.ProceedsPool {
		t.Fatalf("settings = %+v, want 30%% and pool (the second PATCH kept the first)", got)
	}
	id := seedItem(t, gm)
	if it, _ := gm.cfg.Store.GetItem(context.Background(), "41", id); it.SalePercent != 30 {
		t.Fatalf("released item sale_percent = %d, want the party's 30", it.SalePercent)
	}
}

func TestSettings_PatchRejectsBadBodies(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	router := partyRoutes(gm)
	for name, body := range map[string]string{
		"nothing":       `{}`,
		"over 100":      `{"default_sale_percent":101}`,
		"negative":      `{"default_sale_percent":-1}`,
		"bad proceeds":  `{"sale_proceeds":"bank"}`,
		"bad coin rule": `{"coin_rule":"barter"}`,
		"unknown field": `{"currency":"gp"}`,
	} {
		if rec := do(t, router, http.MethodPatch, settingsPath, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: PATCH = %d, want 400; body=%s", name, rec.Code, rec.Body)
		}
	}
	if got := getSettings(t, gm); got.DefaultSalePercent != 50 {
		t.Fatalf("a rejected PATCH changed the settings: %+v", got)
	}
}

func TestSettings_PlayersReadButOnlyTheGMWrites(t *testing.T) {
	mem := newMem()
	player := newHandlerMem(t, false, 0, mem)
	if rec := do(t, partyRoutes(player), http.MethodPatch, settingsPath, `{"default_sale_percent":10}`); rec.Code != http.StatusForbidden {
		t.Fatalf("player PATCH = %d, want 403", rec.Code)
	}
	if got := getSettings(t, player); got.DefaultSalePercent != 50 {
		t.Fatalf("player GET = %+v", got)
	}
}

func TestSettings_ConcurrentEditIs409(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	if rec := do(t, partyRoutes(gm), http.MethodPatch, settingsPath, `{"default_sale_percent":40}`); rec.Code != http.StatusOK {
		t.Fatalf("seed PATCH = %d", rec.Code) // fires nothing: race.before is still nil
	}
	race.before = func() { // another GM's edit lands between read and write
		if _, err := st.UpdateParty(context.Background(), "41", func(p model.Party) (model.Party, error) {
			p.SaleProceeds = model.ProceedsPool
			return p, nil
		}); err != nil {
			t.Errorf("parallel edit: %v", err)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPatch, settingsPath, `{"default_sale_percent":20}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("PATCH over a concurrent edit = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if got := getSettings(t, gm); got.SaleProceeds != model.ProceedsPool || got.DefaultSalePercent != 40 {
		t.Fatalf("settings = %+v; the other GM's edit must survive", got)
	}
}

func TestSettings_FirstSaveRacingAnotherIs409(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	race.before = func() { // both GMs save first-ever settings at once
		_, _ = st.UpdateParty(context.Background(), "41", func(p model.Party) (model.Party, error) {
			p.SaleProceeds = model.ProceedsPool
			return p, nil
		})
	}
	if rec := do(t, partyRoutes(gm), http.MethodPatch, settingsPath, `{"default_sale_percent":20}`); rec.Code != http.StatusConflict {
		t.Fatalf("first-save race = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}

func TestSell_PoolProceedsCreditThePool(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	router := partyRoutes(gm)
	id := seedItem(t, gm)
	if rec := do(t, router, http.MethodPatch, itemPath(id), `{"owner":"CHARACTER#1"}`); rec.Code != http.StatusOK {
		t.Fatalf("assign = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPatch, settingsPath, `{"sale_proceeds":"pool"}`); rec.Code != http.StatusOK {
		t.Fatalf("settings = %d", rec.Code)
	}
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"S1","coins":{"gp":8}}`); rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d; body=%s", rec.Code, rec.Body)
	}
	var tv treasureResult
	_ = json.Unmarshal(do(t, router, http.MethodGet, treasurePath, "").Body.Bytes(), &tv)
	if tv.Balances[model.OwnerPool].GP != 8 || tv.Balances["CHARACTER#1"].GP != 0 {
		t.Fatalf("balances = %+v; a pool-proceeds party credits the pool, not the holder", tv.Balances)
	}
}

func TestSettings_RowSavedBeforeSaleProceedsReadsAsOwner(t *testing.T) {
	gm, mem := newHandler(t, true, 0)
	row := map[string]types.AttributeValue{ // as stored before 54w6.3 added sale_proceeds
		"pk":      &types.AttributeValueMemberS{Value: "PARTY#41"},
		"sk":      &types.AttributeValueMemberS{Value: "SETTINGS"},
		"payload": &types.AttributeValueMemberS{Value: `{"game_id":"41","default_sale_percent":40}`},
	}
	mem.items[ck(row)] = row
	if got := getSettings(t, gm); got.SaleProceeds != model.ProceedsOwner || got.DefaultSalePercent != 40 || got.CoinRule != model.CoinFungible {
		t.Fatalf("legacy row = %+v, want 40%%, owner and fungible", got)
	}
	router := partyRoutes(gm)
	id := seedItem(t, gm)
	if rec := do(t, router, http.MethodPatch, itemPath(id), `{"owner":"CHARACTER#1"}`); rec.Code != http.StatusOK {
		t.Fatalf("assign = %d", rec.Code)
	}
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"S1","coins":{"gp":3}}`); rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d; body=%s", rec.Code, rec.Body)
	}
	var tv treasureResult
	_ = json.Unmarshal(do(t, router, http.MethodGet, treasurePath, "").Body.Bytes(), &tv)
	if tv.Balances["CHARACTER#1"].GP != 3 {
		t.Fatalf("balances = %+v; a legacy row's sale credits the holder", tv.Balances)
	}
}

// settingsReadFails fails reads of the SETTINGS row once armed, nothing else.
type settingsReadFails struct {
	*memDynamo
	armed bool
}

func (d *settingsReadFails) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.armed && av(in.Key["sk"]) == "SETTINGS" {
		return nil, errBoom
	}
	return d.memDynamo.GetItem(ctx, in, opts...)
}

func TestSettings_LoadFailuresAre500(t *testing.T) {
	base, _ := newHandler(t, true, 0)
	db := &settingsReadFails{memDynamo: newMem()}
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(db, "t")
	router := partyRoutes(h)
	id := seedItem(t, h)
	db.armed = true
	for name, req := range map[string][3]string{
		"GET settings":   {http.MethodGet, settingsPath, ""},
		"PATCH settings": {http.MethodPatch, settingsPath, `{"default_sale_percent":20}`},
		"sell":           {http.MethodPost, sellPath(id), `{"client_ulid":"S1","coins":{"gp":1}}`},
		"release":        {http.MethodPost, relPath, `{"client_ulid":"R9","items":[{"ref":{"game_id":"g"},"qty":1,"name":"x"}]}`},
	} {
		if rec := do(t, router, req[0], req[1], req[2]); rec.Code != http.StatusInternalServerError {
			t.Errorf("%s with a failing settings read = %d, want 500; body=%s", name, rec.Code, rec.Body)
		}
	}
}
