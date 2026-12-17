package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fakeDynamo is an in-memory DynamoAPI keyed by "pk\x00sk".
type fakeDynamo struct {
	items map[string]map[string]types.AttributeValue
}

func newFake() *fakeDynamo {
	return &fakeDynamo{items: map[string]map[string]types.AttributeValue{}}
}

func s(av types.AttributeValue) string { return av.(*types.AttributeValueMemberS).Value }

func compositeKey(k map[string]types.AttributeValue) string {
	return s(k["pk"]) + "\x00" + s(k["sk"])
}

func (f *fakeDynamo) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if aws.ToString(in.ConditionExpression) == "attribute_not_exists(pk)" {
		if _, exists := f.items[compositeKey(in.Item)]; exists {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	f.items[compositeKey(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (f *fakeDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: f.items[compositeKey(in.Key)]}, nil
}

func (f *fakeDynamo) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	delete(f.items, compositeKey(in.Key))
	return &dynamodb.DeleteItemOutput{}, nil
}

func (f *fakeDynamo) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk := s(in.ExpressionAttributeValues[":pk"])
	skPrefix := s(in.ExpressionAttributeValues[":sk"])
	var out []map[string]types.AttributeValue
	for _, item := range f.items {
		if s(item["pk"]) == pk && strings.HasPrefix(s(item["sk"]), skPrefix) {
			out = append(out, item)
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
func (f *fakeDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, ti := range in.TransactItems {
		cur, exists := f.items[compositeKey(ti.Put.Item)]
		switch aws.ToString(ti.Put.ConditionExpression) {
		case "payload = :old":
			if !exists || s(cur["payload"]) != s(ti.Put.ExpressionAttributeValues[":old"]) {
				return nil, conditionFailed()
			}
		case "attribute_not_exists(pk)":
			if exists {
				return nil, conditionFailed()
			}
		}
	}
	for _, ti := range in.TransactItems {
		f.items[compositeKey(ti.Put.Item)] = ti.Put.Item
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func sampleItem(id string) model.Item {
	return model.Item{
		ID:          id,
		Ref:         model.ContentRef{GameID: "Weapons:1"},
		Name:        "Longsword",
		Qty:         1,
		Masked:      true,
		MaskLabel:   "a plain sword",
		Owner:       model.OwnerPool,
		SalePercent: 50,
		SaleClass:   model.SaleNormal,
		Status:      model.StatusHeld,
		History:     []model.ItemEvent{{At: time.Now().UTC().Truncate(time.Second), Kind: "released"}},
	}
}

func TestStore_ItemRoundTripAndListScoped(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()

	if err := seedItem(st, ctx, "g1", sampleItem("ITEMA")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	if err := seedItem(st, ctx, "g1", sampleItem("ITEMB")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	if err := seedItem(st, ctx, "g2", sampleItem("ITEMC")); err != nil { // other party
		t.Fatalf("PutItem: %v", err)
	}

	items, err := st.ListItems(ctx, "g1")
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListItems = %d, want 2 (must not leak the other party)", len(items))
	}
	// Sorted by id.
	if items[0].ID != "ITEMA" || items[1].ID != "ITEMB" {
		t.Fatalf("ListItems not id-sorted: %v, %v", items[0].ID, items[1].ID)
	}
}

func TestStore_GetItemFoundAndNotFound(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()

	if _, err := st.GetItem(ctx, "g1", "ITEMA"); err != ErrNotFound {
		t.Fatalf("GetItem unset = %v, want ErrNotFound", err)
	}
	if err := seedItem(st, ctx, "g1", sampleItem("ITEMA")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	got, err := st.GetItem(ctx, "g1", "ITEMA")
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if got.ID != "ITEMA" || got.Name != "Longsword" {
		t.Fatalf("GetItem round-trip = %+v", got)
	}
	// Scoped to its party: another party's id must not match.
	if _, err := st.GetItem(ctx, "g2", "ITEMA"); err != ErrNotFound {
		t.Fatalf("GetItem cross-party = %v, want ErrNotFound", err)
	}
}

func TestStore_ListItemsEmptyIsNonNil(t *testing.T) {
	got, err := New(newFake(), "t").ListItems(context.Background(), "nobody")
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	if got == nil {
		t.Fatal("ListItems returned nil; must be non-nil so it encodes as []")
	}
}

func TestStore_PartyRoundTripAndNotFound(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()

	if _, err := st.GetParty(ctx, "g1"); err != ErrNotFound {
		t.Fatalf("GetParty unset = %v, want ErrNotFound", err)
	}
	if _, err := st.UpdateParty(ctx, "g1", func(p model.Party) (model.Party, error) {
		p.DefaultSalePercent = 75
		return p, nil
	}); err != nil {
		t.Fatalf("UpdateParty: %v", err)
	}
	got, err := st.GetParty(ctx, "g1")
	if err != nil {
		t.Fatalf("GetParty: %v", err)
	}
	if got.DefaultSalePercent != 75 {
		t.Fatalf("party round-trip = %+v, want 75", got)
	}

	// The settings singleton must not surface in item/ledger lists.
	if items, _ := st.ListItems(ctx, "g1"); len(items) != 0 {
		t.Fatalf("ListItems picked up the settings singleton: %d", len(items))
	}
	if ledger, _ := st.ListLedger(ctx, "g1"); len(ledger) != 0 {
		t.Fatalf("ListLedger picked up the settings singleton: %d", len(ledger))
	}
}

func TestStore_LedgerAndGetEntry(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()

	// A release entry keyed by its client_ulid.
	rel := model.LedgerEntry{ID: "CLIENTULID1", Kind: model.LedgerRelease, Coins: model.Currency{GP: 10}, At: time.Now().UTC(), ItemIDs: []string{"ITEMA"}}
	if err := st.PutLedger(ctx, "g1", rel); err != nil {
		t.Fatalf("PutLedger: %v", err)
	}
	adj := model.LedgerEntry{ID: "ADJ1", Kind: model.LedgerAdjust, At: time.Now().UTC()}
	if err := st.PutLedger(ctx, "g1", adj); err != nil {
		t.Fatalf("PutLedger: %v", err)
	}

	// GetLedgerEntry returns an entry of ANY kind by id — the create-paths rely on
	// this to detect cross-kind id collisions (release vs currency move), 5l2p.
	got, found, err := st.GetLedgerEntry(ctx, "g1", "CLIENTULID1")
	if err != nil || !found {
		t.Fatalf("GetLedgerEntry(release) = (%+v, %v, %v), want found", got, found, err)
	}
	if got.Kind != model.LedgerRelease || len(got.ItemIDs) != 1 || got.ItemIDs[0] != "ITEMA" {
		t.Fatalf("found release wrong: %+v", got)
	}
	if got, found, _ := st.GetLedgerEntry(ctx, "g1", "ADJ1"); !found || got.Kind != model.LedgerAdjust {
		t.Fatalf("GetLedgerEntry(adjust) = (%+v, found=%v), want found adjust", got, found)
	}
	if _, found, _ := st.GetLedgerEntry(ctx, "g1", "nope"); found {
		t.Fatal("GetLedgerEntry matched a missing id")
	}

	list, err := st.ListLedger(ctx, "g1")
	if err != nil {
		t.Fatalf("ListLedger: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListLedger = %d, want 2", len(list))
	}
}

func TestStore_ListLedgerSortsByTime(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// EB release ids are random hex: id order isn't time order. Equal times tie-break by id.
	for _, e := range []model.LedgerEntry{{ID: "a", At: t0.Add(2 * time.Hour)}, {ID: "z", At: t0}, {ID: "m", At: t0.Add(time.Hour)}, {ID: "b", At: t0.Add(time.Hour)}} {
		e.Kind = model.LedgerAdjust
		if err := st.PutLedger(ctx, "g1", e); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.ListLedger(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range list {
		ids = append(ids, e.ID)
	}
	if got := strings.Join(ids, ","); got != "z,b,m,a" {
		t.Fatalf("ledger order = %s, want z,b,m,a", got)
	}
}

func TestStore_TradeRoundTripAndIsolation(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()

	if _, found, err := st.GetTrade(ctx, "g1", "TRADEA"); err != nil || found {
		t.Fatalf("GetTrade unset = (found=%v, err=%v), want not-found", found, err)
	}

	tr := model.Trade{
		ID: "TRADEA", From: model.OwnerPool, To: "CHARACTER#1",
		ItemIDs: []string{"ITEMA"}, Coins: model.Currency{GP: 5},
		Status: model.TradeOffered, CreatedAt: time.Now().UTC().Truncate(time.Second),
	}
	if err := st.PutTrade(ctx, "g1", tr); err != nil {
		t.Fatalf("PutTrade: %v", err)
	}
	if err := st.PutTrade(ctx, "g1", model.Trade{ID: "TRADEB", From: "CHARACTER#1", To: model.OwnerPool, Coins: model.Currency{GP: 1}, Status: model.TradeDeclined}); err != nil {
		t.Fatalf("PutTrade: %v", err)
	}
	if err := st.PutTrade(ctx, "g2", model.Trade{ID: "TRADEC", Status: model.TradeOffered}); err != nil { // other party
		t.Fatalf("PutTrade: %v", err)
	}

	got, found, err := st.GetTrade(ctx, "g1", "TRADEA")
	if err != nil || !found {
		t.Fatalf("GetTrade = (found=%v, err=%v), want found", found, err)
	}
	if got.To != "CHARACTER#1" || len(got.ItemIDs) != 1 || got.Coins.GP != 5 {
		t.Fatalf("trade round-trip lost fields: %+v", got)
	}

	trades, err := st.ListTrades(ctx, "g1")
	if err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	if len(trades) != 2 {
		t.Fatalf("ListTrades = %d, want 2 (must not leak the other party)", len(trades))
	}
	if trades[0].ID != "TRADEA" || trades[1].ID != "TRADEB" {
		t.Fatalf("ListTrades not id-sorted: %v", trades)
	}

	// TRADE# must be isolated from ITEM#/LEDGER#: a trade must not surface in those.
	if err := seedItem(st, ctx, "g1", sampleItem("ITEMA")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	if err := st.PutLedger(ctx, "g1", model.LedgerEntry{ID: "LED1", Kind: model.LedgerAdjust}); err != nil {
		t.Fatalf("PutLedger: %v", err)
	}
	if items, _ := st.ListItems(ctx, "g1"); len(items) != 1 {
		t.Fatalf("ListItems picked up trades/ledger: %d, want 1", len(items))
	}
	if ledger, _ := st.ListLedger(ctx, "g1"); len(ledger) != 1 {
		t.Fatalf("ListLedger picked up trades/items: %d, want 1", len(ledger))
	}
	if trades, _ := st.ListTrades(ctx, "g1"); len(trades) != 2 {
		t.Fatalf("ListTrades picked up items/ledger: %d, want 2", len(trades))
	}
}

func TestStore_SellItemConflictWritesNothing(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()
	if err := seedItem(st, ctx, "g1", sampleItem("ITEMA")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	now := time.Now().UTC()

	// Another writer changes the item between SellItem's read and its write.
	_, _, err := st.SellItem(ctx, "g1", "ITEMA", func(it model.Item) (model.Item, *model.Item, model.LedgerEntry, error) {
		edited := it
		edited.Name = "renamed meanwhile"
		if err := seedItem(st, ctx, "g1", edited); err != nil {
			t.Fatalf("PutItem: %v", err)
		}
		return model.ApplyPartialSale(it, model.SellInput{ClientULID: "SALE1", Coins: model.Currency{GP: 5}}, now, it.Owner)
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("SellItem err = %v, want ErrConflict", err)
	}
	if _, found, _ := st.GetLedgerEntry(ctx, "g1", "SALE1"); found {
		t.Fatal("a conflicted sale still wrote its ledger entry")
	}
	if it, _ := st.GetItem(ctx, "g1", "ITEMA"); it.Status == model.StatusSold {
		t.Fatal("a conflicted sale still marked the item sold")
	}

	// With no interference the same sale goes through.
	sold, entry, err := st.SellItem(ctx, "g1", "ITEMA", func(it model.Item) (model.Item, *model.Item, model.LedgerEntry, error) {
		return model.ApplyPartialSale(it, model.SellInput{ClientULID: "SALE1", Coins: model.Currency{GP: 5}}, now, it.Owner)
	})
	if err != nil || sold.Status != model.StatusSold || entry.Kind != model.LedgerSale {
		t.Fatalf("SellItem = %+v, %+v, %v", sold, entry, err)
	}
}

func TestStore_LedgerIsAppendOnly(t *testing.T) {
	st := New(newFake(), "t")
	ctx := context.Background()
	sale := model.LedgerEntry{ID: "L1", Kind: model.LedgerSale, Coins: model.Currency{GP: 5}}
	if err := st.PutLedger(ctx, "g1", sale); err != nil {
		t.Fatalf("PutLedger: %v", err)
	}
	if err := st.PutLedger(ctx, "g1", model.LedgerEntry{ID: "L1", Kind: model.LedgerAdjust}); !errors.Is(err, ErrConflict) {
		t.Fatalf("PutLedger over an existing id = %v, want ErrConflict", err)
	}
	if e, _, _ := st.GetLedgerEntry(ctx, "g1", "L1"); e.Kind != model.LedgerSale {
		t.Fatalf("entry was overwritten: %+v", e)
	}

	// A sale whose ledger id is taken writes nothing, not even the item.
	if err := seedItem(st, ctx, "g1", sampleItem("ITEMA")); err != nil {
		t.Fatalf("PutItem: %v", err)
	}
	_, _, err := st.SellItem(ctx, "g1", "ITEMA", func(it model.Item) (model.Item, *model.Item, model.LedgerEntry, error) {
		return model.ApplyPartialSale(it, model.SellInput{ClientULID: "L1", Coins: model.Currency{GP: 1}}, time.Now().UTC(), it.Owner)
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("SellItem onto a taken ledger id = %v, want ErrConflict", err)
	}
	if it, _ := st.GetItem(ctx, "g1", "ITEMA"); it.Status == model.StatusSold {
		t.Fatal("item was marked sold although its sale was refused")
	}
}

func TestConflictOr_OnlyConflictsAreConflicts(t *testing.T) {
	cancel := func(code string) error {
		return &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String(code)}}}
	}
	for code, want := range map[string]bool{"ConditionalCheckFailed": true, "TransactionConflict": true, "ThrottlingError": false} {
		if got := errors.Is(conflictOr(cancel(code)), ErrConflict); got != want {
			t.Fatalf("%s: conflict = %v, want %v", code, got, want)
		}
	}
	if !errors.Is(conflictOr(&types.ConditionalCheckFailedException{}), ErrConflict) {
		t.Fatal("a failed put condition is not a conflict")
	}
}

// seedItem writes an item directly, as a release would. Production code has no
// unconditional item write (UpdateItem conditions on the payload read).
func seedItem(s *Store, ctx context.Context, gameID string, it model.Item) error {
	return s.putPayload(ctx, key(gameID, itemSK(it.ID)), it)
}

// A read or write that races a transaction on the same item is a retryable conflict.
func TestConflictOr_TransactionConflictIsConflict(t *testing.T) {
	if err := conflictOr(&types.TransactionConflictException{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflictOr(TransactionConflictException) = %v, want ErrConflict", err)
	}
}
