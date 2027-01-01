package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-chi/chi/v5"
)

// --- in-memory DynamoAPI (mirrors store's own test fake) ---

type memDynamo struct {
	items map[string]map[string]types.AttributeValue
}

func newMem() *memDynamo {
	return &memDynamo{items: map[string]map[string]types.AttributeValue{}}
}
func av(v types.AttributeValue) string            { return v.(*types.AttributeValueMemberS).Value }
func ck(k map[string]types.AttributeValue) string { return av(k["pk"]) + "\x00" + av(k["sk"]) }

func (m *memDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	cur, exists := m.items[ck(in.Item)]
	switch aws.ToString(in.ConditionExpression) {
	case "attribute_not_exists(pk)":
		if exists {
			return nil, &types.ConditionalCheckFailedException{}
		}
	case "payload = :old":
		if !exists || av(cur["payload"]) != av(in.ExpressionAttributeValues[":old"]) {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	m.items[ck(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}
func (m *memDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: m.items[ck(in.Key)]}, nil
}
func (m *memDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	delete(m.items, ck(in.Key))
	return &dynamodb.DeleteItemOutput{}, nil
}
func (m *memDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk := av(in.ExpressionAttributeValues[":pk"])
	prefix := "" // a pk-only query (HasPartyData) has no :sk
	if v, ok := in.ExpressionAttributeValues[":sk"]; ok {
		// Like DynamoDB: an empty string in a key condition is a ValidationException.
		if prefix = av(v); prefix == "" {
			return nil, errors.New("ValidationException: empty string value for key attribute sk")
		}
	}
	var out []map[string]types.AttributeValue
	for _, it := range m.items {
		if av(it["pk"]) == pk && strings.HasPrefix(av(it["sk"]), prefix) {
			out = append(out, it)
		}
	}
	return &dynamodb.QueryOutput{Items: out}, nil
}

// conditionFailed is the cancel DynamoDB returns when a transaction's condition fails.
func conditionFailed() error {
	return &types.TransactionCanceledException{
		CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}},
	}
}

// TransactWriteItems applies the puts all-or-nothing, honouring the two
// conditions the store uses: "payload = :old" and "attribute_not_exists(pk)".
func (m *memDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, ti := range in.TransactItems {
		var k, vals map[string]types.AttributeValue
		var cond string
		if ti.Put != nil {
			k, cond, vals = ti.Put.Item, aws.ToString(ti.Put.ConditionExpression), ti.Put.ExpressionAttributeValues
		} else {
			k, cond, vals = ti.Delete.Key, aws.ToString(ti.Delete.ConditionExpression), ti.Delete.ExpressionAttributeValues
		}
		cur, exists := m.items[ck(k)]
		switch cond {
		case "payload = :old":
			if !exists || av(cur["payload"]) != av(vals[":old"]) {
				return nil, conditionFailed()
			}
		case "attribute_not_exists(pk)":
			if exists {
				return nil, conditionFailed()
			}
		}
	}
	for _, ti := range in.TransactItems {
		if ti.Put != nil {
			m.items[ck(ti.Put.Item)] = ti.Put.Item
		} else {
			delete(m.items, ck(ti.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

// partyRoutes mounts the party subtree with its real gates, seeding the
// verified-token context the auth middleware would set. This isolates the gates +
// handlers from the JWT machinery (covered in auth_test).
func partyRoutes(h *handler) http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := auth.WithSubject(auth.WithRawToken(req.Context(), "user-bearer"), testSub)
			ctx = auth.WithAccess(ctx, testAccess)
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	h.routes(r, func(next http.Handler) http.Handler { return next })
	return r
}

// testAccess is the caller's token's view of the apps; access_test.go closes it.
var testAccess = auth.Access{Apps: []string{appName}, OwnPage: true}

// gmServer returns a lets-roll stub reporting the given GM status, or a raw status
// code when statusCode != 0.
func gmServer(t *testing.T, amGM bool, statusCode int) *httptest.Server {
	return rosterServer(t, amGM, statusCode, 0)
}

// testRoster is lets-roll's roster in tests: the caller (testSub, seeded by
// partyRoutes) plays CHARACTER#1; another user plays CHARACTER#2.
var testRoster = []letsroll.Member{{PrincipalID: "7", CharacterID: 1}, {PrincipalID: "8", CharacterID: 2}}

var testSub = "7" // var so asUser can swap identities (no test here runs in parallel)

// rosterServer stubs lets-roll: /members answers rosterStatus (0 = testRoster),
// everything else answers statusCode (0 = the game, with amGM).
func rosterServer(t *testing.T, amGM bool, statusCode, rosterStatus int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/games" {
			createGameServer(w, r)
			return
		}
		code := statusCode
		if strings.HasSuffix(r.URL.Path, "/members") {
			code = rosterStatus
		}
		if code != 0 {
			w.WriteHeader(code)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/members") {
			_ = json.NewEncoder(w).Encode(testRoster)
			return
		}
		_ = json.NewEncoder(w).Encode(letsroll.Game{ID: 1, Name: "Camp", AmGM: amGM})
	}))
}

// newHandlerMem builds a handler over a shared mem store + a lets-roll stub, so
// two handlers (GM and player) can share one store.
func newHandlerMem(t *testing.T, amGM bool, status int, mem *memDynamo) *handler {
	t.Helper()
	srv := gmServer(t, amGM, status)
	t.Cleanup(srv.Close)
	return &handler{cfg: Config{
		Env:      "test",
		Store:    store.New(mem, "t"),
		LetsRoll: letsroll.New(srv.URL),
	}}
}

func newHandler(t *testing.T, amGM bool, status int) (*handler, *memDynamo) {
	mem := newMem()
	return newHandlerMem(t, amGM, status, mem), mem
}

func do(t *testing.T, router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, r)
	return rec
}

const relPath = "/api/party/parties/41/releases"
const treasurePath = "/api/party/parties/41/treasure"

func TestRelease_NonGMIs403(t *testing.T) {
	h, _ := newHandler(t, false, 0)
	rec := do(t, partyRoutes(h), http.MethodPost, relPath,
		`{"client_ulid":"C1","items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-GM release = %d, want 403; body=%s", rec.Code, rec.Body)
	}
}

func TestRelease_NonMemberIs403(t *testing.T) {
	h, _ := newHandler(t, false, http.StatusNotFound) // lets-roll: not a member
	rec := do(t, partyRoutes(h), http.MethodGet, treasurePath, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member treasure = %d, want 403", rec.Code)
	}
}

func TestRelease_LetsRollOutageIs502(t *testing.T) {
	h, _ := newHandler(t, false, http.StatusInternalServerError)
	rec := do(t, partyRoutes(h), http.MethodGet, treasurePath, "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream outage = %d, want 502 (must not fall through to allow)", rec.Code)
	}
}

func TestRelease_HappyPathCreatesItemsAndLedger(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)

	body := `{"client_ulid":"C1","coins":{"gp":25},"items":[
		{"ref":{"game_id":"Weapons:1"},"variant":"Striking (Greater)","name":"Longsword","qty":1},
		{"ref":{"game_id":"Gems:1"},"name":"Ruby","qty":3,"sale_class":"pure_treasure"}
	]}`
	rec := do(t, router, http.MethodPost, relPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("release = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var res releaseResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("created %d items, want 2", len(res.Items))
	}
	for _, it := range res.Items {
		if it.ID == "" || it.Owner != model.OwnerPool || it.Status != model.StatusHeld {
			t.Fatalf("item server-owned fields wrong: %+v", it)
		}
	}
	// pure_treasure forces sale_percent 100; the normal item took the fallback (50).
	var ruby, sword model.Item
	for _, it := range res.Items {
		if it.SaleClass == model.SalePureTreasure {
			ruby = it
		} else {
			sword = it
		}
	}
	if ruby.SalePercent != 100 {
		t.Fatalf("pure_treasure sale_percent = %d, want 100", ruby.SalePercent)
	}
	if sword.Variant != "Striking (Greater)" || ruby.Variant != "" {
		t.Fatalf("variant not carried through: sword %q, ruby %q", sword.Variant, ruby.Variant)
	}
	if sword.SalePercent != model.DefaultSalePercentFallback {
		t.Fatalf("normal sale_percent = %d, want fallback %d", sword.SalePercent, model.DefaultSalePercentFallback)
	}
	// The ledger entry carries the coins + its idempotency id.
	if res.Ledger.ID != "C1" || res.Ledger.Kind != model.LedgerRelease || res.Ledger.Coins.GP != 25 {
		t.Fatalf("ledger entry wrong: %+v", res.Ledger)
	}
	if len(res.Ledger.ItemIDs) != 2 {
		t.Fatalf("ledger did not record the item ids: %+v", res.Ledger.ItemIDs)
	}
}

func TestRelease_IdempotentReplay(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)

	body := `{"client_ulid":"DUP","coins":{"gp":5},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`
	rec := do(t, router, http.MethodPost, relPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("first release = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var first releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &first)

	// Replay with the SAME client_ulid → 200, no duplicate items, same result.
	rec = do(t, router, http.MethodPost, relPath, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var second releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &second)
	if len(second.Items) != 1 || second.Items[0].ID != first.Items[0].ID {
		t.Fatalf("replay returned different items: first=%+v second=%+v", first.Items, second.Items)
	}

	// The pool must hold exactly one item, not two (same GM handler, same store).
	rec = do(t, router, http.MethodGet, treasurePath, "")
	var tr treasureResult
	_ = json.Unmarshal(rec.Body.Bytes(), &tr)
	if len(tr.Items) != 1 {
		t.Fatalf("replay duplicated items: pool has %d, want 1", len(tr.Items))
	}
}

func TestGetTreasure_MasksForPlayerNotGM(t *testing.T) {
	mem := newMem()
	gm := newHandlerMem(t, true, 0, mem)
	player := newHandlerMem(t, false, 0, mem)

	// GM releases a masked, unidentified item.
	body := `{"client_ulid":"C1","items":[{"ref":{"game_id":"Weapons:flaming"},"name":"Flaming Longsword","qty":1,"masked":true,"mask_label":"a warm sword","identify_dc":20}]}`
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("release = %d, want 201; body=%s", rec.Code, rec.Body)
	}

	// Player sees the masked view: no ref, name is the mask label.
	rec = do(t, partyRoutes(player), http.MethodGet, treasurePath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("player treasure = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var pv treasureResult
	_ = json.Unmarshal(rec.Body.Bytes(), &pv)
	if len(pv.Items) != 1 {
		t.Fatalf("player sees %d items, want 1", len(pv.Items))
	}
	if pv.Items[0].Name != "a warm sword" || pv.Items[0].Ref.GameID != "" {
		t.Fatalf("player view not masked: %+v", pv.Items[0])
	}

	// GM sees the full item.
	rec = do(t, partyRoutes(gm), http.MethodGet, treasurePath, "")
	var gv treasureResult
	_ = json.Unmarshal(rec.Body.Bytes(), &gv)
	if gv.Items[0].Name != "Flaming Longsword" || gv.Items[0].Ref.GameID != "Weapons:flaming" {
		t.Fatalf("GM view was masked: %+v", gv.Items[0])
	}
}

// quck: entry ids survive release and read at every level, are hidden with a masked
// item, and are enough to name content.
func TestRelease_KeepsEntryIDs(t *testing.T) {
	mem := newMem()
	gm := newHandlerMem(t, true, 0, mem)
	player := newHandlerMem(t, false, 0, mem)
	refs := []string{
		`{"entry_id":"e1","game_id":"g1","version":"1.4"}`,
		`{"base":{"entry_id":"e2","game_id":"g2"},"modifications":[{"effect_entry_id":"e3","effect_game_id":"g3"}],"json":{"name":"x"}}`,
		`{"entry_id":"e4"}`,
	}
	for i, ref := range refs {
		body := fmt.Sprintf(`{"client_ulid":"E%d","items":[{"ref":%s,"name":"x","qty":1,"masked":true}]}`, i, ref)
		if rec := do(t, partyRoutes(gm), http.MethodPost, relPath, body); rec.Code != http.StatusCreated {
			t.Fatalf("release %s = %d; body=%s", ref, rec.Code, rec.Body)
		}
	}
	got := do(t, partyRoutes(gm), http.MethodGet, treasurePath, "").Body.String()
	for _, ref := range refs {
		if !strings.Contains(got, `"ref":`+ref) {
			t.Errorf("GM view lost %s: %s", ref, got)
		}
	}
	if got := do(t, partyRoutes(player), http.MethodGet, treasurePath, "").Body.String(); strings.Contains(got, "entry_id") {
		t.Errorf("masked item shows an entry id: %s", got)
	}
}

// A realized value survives release, storage and a split; 0 stays distinct from
// absent, same-ref lines stay separate, and masked loot hides it from players (5nf0).
func TestRelease_KeepsRealizedValue(t *testing.T) {
	h, db := newHandler(t, true, 0)
	body := `{"client_ulid":"VAL","items":[
		{"ref":{"game_id":"g"},"name":"tiered","qty":3,"value_cp":2000},
		{"ref":{"game_id":"g"},"name":"ruined","qty":1,"value_cp":0},
		{"ref":{"game_id":"g"},"name":"normal","qty":1},
		{"ref":{"game_id":"g"},"name":"secret","qty":1,"value_cp":4000,"masked":true,"mask_label":"hidden"}]}`
	rec := do(t, partyRoutes(h), http.MethodPost, relPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("release = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var res releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	tiered := res.Items[0].ID
	if rec := do(t, partyRoutes(h), http.MethodPost, sellPath(tiered), `{"client_ulid":"PART","qty":1,"coins":{"gp":10}}`); rec.Code != http.StatusCreated {
		t.Fatalf("partial sale = %d; body=%s", rec.Code, rec.Body)
	}

	values := func(h *handler) map[string]string {
		var tr treasureResult
		_ = json.Unmarshal(do(t, partyRoutes(h), http.MethodGet, treasurePath, "").Body.Bytes(), &tr)
		out := map[string]string{}
		for _, it := range tr.Items {
			key, v := it.Name, "absent"
			if it.ID == "PART" {
				key = "part"
			}
			if it.ValueCp != nil {
				v = strconv.Itoa(*it.ValueCp)
			}
			out[key] = v
		}
		return out
	}
	want := map[string]string{"tiered": "2000", "part": "2000", "ruined": "0", "normal": "absent", "secret": "4000"}
	if got := values(h); !maps.Equal(got, want) {
		t.Fatalf("GM sees %v, want %v", got, want)
	}
	player := newHandlerMem(t, false, 0, db)
	delete(want, "secret")
	want["hidden"] = "absent"
	if got := values(player); !maps.Equal(got, want) {
		t.Fatalf("player sees %v, want %v", got, want)
	}

	if rec := do(t, partyRoutes(h), http.MethodPost, relPath, `{"client_ulid":"NEG","items":[{"ref":{"game_id":"g"},"name":"x","qty":1,"value_cp":-1}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative value_cp = %d, want 400", rec.Code)
	}
}

func TestRelease_RejectsBadBody(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	for name, body := range map[string]string{
		"missing client_ulid": `{"items":[{"ref":{"game_id":"g"},"qty":1}]}`,
		"empty ref":           `{"client_ulid":"C1","items":[{"qty":1}]}`,
		"unknown field":       `{"client_ulid":"C1","bogus":1}`,
		"malformed json":      `{`,
		"over 99 items":       `{"client_ulid":"C1","items":[` + strings.Repeat(`{"ref":{"game_id":"g"},"qty":1},`, 99) + `{"ref":{"game_id":"g"},"qty":1}]}`,
	} {
		if rec := do(t, router, http.MethodPost, relPath, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: = %d, want 400; body=%s", name, rec.Code, rec.Body)
		}
	}
}

// errDynamo fails every operation, to exercise the 500 paths.
type errDynamo struct{}

func (errDynamo) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, errBoom
}
func (errDynamo) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return nil, errBoom
}
func (errDynamo) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return nil, errBoom
}
func (errDynamo) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, errorString("boom")
}
func (errDynamo) DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return nil, errBoom
}

var errBoom = errorString("dynamo down")

type errorString string

func (e errorString) Error() string { return string(e) }

func TestHandlers_StoreErrorsAre500(t *testing.T) {
	srv := gmServer(t, true, 0)
	t.Cleanup(srv.Close)
	h := &handler{cfg: Config{Env: "test", Store: store.New(errDynamo{}, "t"), LetsRoll: letsroll.New(srv.URL)}}
	router := partyRoutes(h)

	// Release: the idempotency check (GetItem) fails first → 500.
	if rec := do(t, router, http.MethodPost, relPath, `{"client_ulid":"C1","items":[{"ref":{"game_id":"g"},"qty":1,"name":"x"}]}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("release under store error = %d, want 500", rec.Code)
	}
	// Item PATCH: loading the item (GetItem) fails → 500, not a 404 or 409.
	if rec := do(t, router, http.MethodPatch, "/api/party/parties/41/items/I1", `{"name":"x"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("item PATCH under store error = %d, want 500", rec.Code)
	}
	// Treasure: the item list (Query) fails → 500.
	if rec := do(t, router, http.MethodGet, treasurePath, ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("treasure under store error = %d, want 500", rec.Code)
	}
}

// lets-roll's find_by casts "1abc" or "01" to game 1, and this stub, like it, answers
// "you're GM" for any id. A party id that's neither a stub nor a canonical game id
// must be a 404 before lets-roll is asked, or a member of game 1 would own a phantom
// party under that id. (EB-api #84's twin)
func TestResolveParty_NonCanonicalGameIDIs404(t *testing.T) {
	h, mem := newHandler(t, true, 0)
	for _, id := range []string{"1abc", "01", "-1", "1e3", "41%20"} {
		for _, rec := range []*httptest.ResponseRecorder{
			do(t, partyRoutes(h), http.MethodGet, "/api/party/parties/"+id+"/treasure", ""),
			do(t, partyRoutes(h), http.MethodPost, "/api/party/parties/"+id+"/ledger", `{"client_ulid":"X1","kind":"assign","to":"POOL","coins":{"gp":1}}`),
		} {
			want(t, rec, http.StatusNotFound, "id "+id)
		}
	}
	if len(mem.items) != 0 {
		t.Fatalf("a phantom party was written: %d rows", len(mem.items))
	}
	want(t, do(t, partyRoutes(h), http.MethodGet, "/api/party/parties/41/treasure", ""), http.StatusOK, "a canonical game id still resolves")
}
