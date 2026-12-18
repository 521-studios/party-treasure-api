// Package store persists the party-treasure aggregates in a DynamoDB single
// table, keyed pk=PARTY#<party_id> / sk=(SETTINGS | ITEM#<ulid> | LEDGER#<ulid> | ...).
// A party id is a lets-roll game id (legacy parties) or a stub's ULID (stub.go).
// Each aggregate is a JSON payload on the item — the service stores and passes
// contentRefs opaquely, it doesn't index into them.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrNotFound is returned when a requested item doesn't exist.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when a conditional write lost to a concurrent change.
var ErrConflict = errors.New("conflict")

// DynamoAPI is the subset of the DynamoDB client the store uses, so tests can
// inject a fake.
type DynamoAPI interface {
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

// Store is the party-treasure persistence layer.
type Store struct {
	db    DynamoAPI
	table string
}

// New wraps a DynamoDB API. The real *dynamodb.Client satisfies DynamoAPI.
func New(db DynamoAPI, table string) *Store {
	return &Store{db: db, table: table}
}

const (
	itemSKPrefix   = "ITEM#"
	ledgerSKPrefix = "LEDGER#"
	tradeSKPrefix  = "TRADE#"
	// tradeVerSKPrefix + owner is a per-owner version row that only trade accepts
	// read, condition on and bump (zd14). Not "TRADE#…", so ListTrades skips it.
	tradeVerSKPrefix = "TRADEVER#"
	settingsSK       = "SETTINGS" // singleton per party; not a prefixed range
)

func partyPK(gameID string) string   { return "PARTY#" + gameID }
func itemSK(id string) string        { return itemSKPrefix + id }
func ledgerSK(id string) string      { return ledgerSKPrefix + id }
func tradeSK(id string) string       { return tradeSKPrefix + id }
func tradeVerSK(owner string) string { return tradeVerSKPrefix + owner }

func key(gameID, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: partyPK(gameID)},
		"sk": &types.AttributeValueMemberS{Value: sk},
	}
}

// withPayload marshals v to JSON and sets it as k's payload attribute.
func withPayload(k map[string]types.AttributeValue, v any) (map[string]types.AttributeValue, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("store: marshal payload: %w", err)
	}
	k["payload"] = &types.AttributeValueMemberS{Value: string(payload)}
	return k, nil
}

// putPayload marshals v to JSON and writes it as the item's payload attribute.
func (s *Store) putPayload(ctx context.Context, k map[string]types.AttributeValue, v any) error {
	k, err := withPayload(k, v)
	if err != nil {
		return err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table),
		Item:      k,
	})
	return err
}

// decodePayload unmarshals an item's payload attribute into T.
func decodePayload[T any](item map[string]types.AttributeValue) (T, error) {
	var v T
	payload, ok := item["payload"].(*types.AttributeValueMemberS)
	if !ok {
		return v, fmt.Errorf("store: item missing payload attribute")
	}
	if err := json.Unmarshal([]byte(payload.Value), &v); err != nil {
		return v, fmt.Errorf("store: unmarshal payload: %w", err)
	}
	return v, nil
}

// queryPrefix returns every item under a party whose sk begins with prefix,
// following DynamoDB pagination (one Query returns at most 1MB).
func (s *Store) queryPrefix(ctx context.Context, gameID, prefix string) ([]map[string]types.AttributeValue, error) {
	return s.queryPK(ctx, partyPK(gameID), prefix)
}

// queryPK is queryPrefix for any partition key.
func (s *Store) queryPK(ctx context.Context, pk, prefix string) ([]map[string]types.AttributeValue, error) {
	cond := "pk = :pk"
	vals := map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}}
	if prefix != "" { // DynamoDB rejects begins_with on an empty string
		cond += " AND begins_with(sk, :sk)"
		vals[":sk"] = &types.AttributeValueMemberS{Value: prefix}
	}
	var items []map[string]types.AttributeValue
	var startKey map[string]types.AttributeValue
	for {
		out, err := s.db.Query(ctx, &dynamodb.QueryInput{
			TableName:                 aws.String(s.table),
			ConsistentRead:            aws.Bool(true),
			KeyConditionExpression:    aws.String(cond),
			ExpressionAttributeValues: vals,
			ExclusiveStartKey:         startKey,
		})
		if err != nil {
			return nil, err
		}
		items = append(items, out.Items...)
		if len(out.LastEvaluatedKey) == 0 {
			return items, nil
		}
		startKey = out.LastEvaluatedKey
	}
}

// --- Party settings ---

// GetParty returns a party's settings, or ErrNotFound when none saved.
func (s *Store) GetParty(ctx context.Context, gameID string) (model.Party, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: aws.Bool(true),
		Key:            key(gameID, settingsSK),
	})
	if err != nil {
		return model.Party{}, err
	}
	if out.Item == nil {
		return model.Party{}, ErrNotFound
	}
	return decodePayload[model.Party](out.Item)
}

// UpdateParty reads a party's settings (model.DefaultParty when none are saved),
// passes them to apply, and writes apply's result only if the row is still the
// one read: unchanged, or still absent. A concurrent settings edit fails with
// ErrConflict instead of being silently overwritten. An error from apply is
// returned unchanged, with nothing written.
func (s *Store) UpdateParty(ctx context.Context, gameID string, apply func(model.Party) (model.Party, error)) (model.Party, error) {
	k := key(gameID, settingsSK)
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.table), Key: k, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return model.Party{}, err
	}
	cur := model.DefaultParty(gameID)
	put := &dynamodb.PutItemInput{TableName: aws.String(s.table), ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if out.Item != nil {
		if cur, err = decodePayload[model.Party](out.Item); err != nil {
			return model.Party{}, err
		}
		put.ConditionExpression = aws.String("payload = :old")
		put.ExpressionAttributeValues = map[string]types.AttributeValue{":old": out.Item["payload"]}
	}
	updated, err := apply(cur.Effective())
	if err != nil {
		return model.Party{}, err
	}
	updated.GameID = gameID
	if put.Item, err = withPayload(key(gameID, settingsSK), updated); err != nil {
		return model.Party{}, err
	}
	if _, err := s.db.PutItem(ctx, put); err != nil {
		return model.Party{}, conflictOr(err)
	}
	return updated, nil
}

// --- Items ---

// UpdateItem reads an item, passes it to apply, and writes apply's result only
// if the item is still the one read. A concurrent trade accept, sale or other
// edit in between fails with ErrConflict, so a stale edit can't put back an old
// owner or status. ErrNotFound when the item is missing; an error from apply is
// returned unchanged, with nothing written.
func (s *Store) UpdateItem(ctx context.Context, gameID, itemID string, apply func(model.Item) (model.Item, error)) (model.Item, error) {
	k := key(gameID, itemSK(itemID))
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.table), Key: k, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return model.Item{}, err
	}
	if out.Item == nil {
		return model.Item{}, ErrNotFound
	}
	it, err := decodePayload[model.Item](out.Item)
	if err != nil {
		return model.Item{}, err
	}
	updated, err := apply(it)
	if err != nil {
		return model.Item{}, err
	}
	av, err := withPayload(key(gameID, itemSK(itemID)), updated)
	if err != nil {
		return model.Item{}, err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:                 aws.String(s.table),
		Item:                      av,
		ConditionExpression:       aws.String("payload = :old"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":old": out.Item["payload"]},
	})
	if err != nil {
		return model.Item{}, conflictOr(err)
	}
	return updated, nil
}

// SellItem reads an item, passes it to apply, and writes apply's item together
// with its new ledger entry in one DynamoDB transaction. The item put is
// conditioned on the payload still being the one read, and the ledger put on the
// id being unused. So a concurrent edit, or a second sale under the same id,
// fails with ErrConflict instead of crediting coins twice. When apply also returns
// a part split off the lot (a partial sale, nwfu), the part is written only if its
// key is new, and it is the item returned as sold. An error from apply is
// returned unchanged, with nothing written.
func (s *Store) SellItem(ctx context.Context, gameID, itemID string,
	apply func(model.Item) (model.Item, *model.Item, model.LedgerEntry, error)) (model.Item, model.LedgerEntry, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: aws.Bool(true),
		Key:            key(gameID, itemSK(itemID)),
	})
	if err != nil {
		return model.Item{}, model.LedgerEntry{}, err
	}
	if out.Item == nil {
		return model.Item{}, model.LedgerEntry{}, ErrNotFound
	}
	it, err := decodePayload[model.Item](out.Item)
	if err != nil {
		return model.Item{}, model.LedgerEntry{}, err
	}
	lot, part, entry, err := apply(it)
	if err != nil {
		return model.Item{}, model.LedgerEntry{}, err
	}
	itemAV, err := withPayload(key(gameID, itemSK(itemID)), lot)
	if err != nil {
		return model.Item{}, model.LedgerEntry{}, err
	}
	ledgerAV, err := withPayload(key(gameID, ledgerSK(entry.ID)), entry)
	if err != nil {
		return model.Item{}, model.LedgerEntry{}, err
	}
	puts := []types.TransactWriteItem{
		{Put: &types.Put{
			TableName:                 aws.String(s.table),
			Item:                      itemAV,
			ConditionExpression:       aws.String("payload = :old"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": out.Item["payload"]},
		}},
		{Put: &types.Put{
			TableName:           aws.String(s.table),
			Item:                ledgerAV,
			ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}},
	}
	sold := lot
	if part != nil {
		partAV, err := withPayload(key(gameID, itemSK(part.ID)), *part)
		if err != nil {
			return model.Item{}, model.LedgerEntry{}, err
		}
		puts = append(puts, types.TransactWriteItem{Put: &types.Put{
			TableName:           aws.String(s.table),
			Item:                partAV,
			ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
		sold = *part
	}
	if _, err = s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: puts}); err != nil {
		return model.Item{}, model.LedgerEntry{}, conflictOr(err)
	}
	return sold, entry, nil
}

// CreateRelease writes a release's new items and its ledger entry in one DynamoDB
// transaction, every put conditioned on its key being unused. So a second release
// under the same client_ulid fails with ErrConflict and writes no items: no orphans
// in the pool. A transaction holds at most 100 actions (ReleaseInput caps items).
func (s *Store) CreateRelease(ctx context.Context, gameID string, items []model.Item, entry model.LedgerEntry) error {
	puts := make([]types.TransactWriteItem, 0, len(items)+1)
	add := func(k map[string]types.AttributeValue, v any) error {
		av, err := withPayload(k, v)
		if err != nil {
			return err
		}
		puts = append(puts, types.TransactWriteItem{Put: &types.Put{
			TableName:           aws.String(s.table),
			Item:                av,
			ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
		return nil
	}
	for _, it := range items {
		if err := add(key(gameID, itemSK(it.ID)), it); err != nil {
			return err
		}
	}
	if err := add(key(gameID, ledgerSK(entry.ID)), entry); err != nil {
		return err
	}
	if _, err := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: puts}); err != nil {
		return conflictOr(err)
	}
	return nil
}

// conflictOr maps a lost conditional write to ErrConflict and returns any other
// error unchanged. A cancelled transaction counts as a conflict only when a
// condition failed or another transaction collided; a throttled or validation
// cancel is a real error.
func conflictOr(err error) error {
	var condFailed *types.ConditionalCheckFailedException
	if errors.As(err, &condFailed) {
		return ErrConflict
	}
	var inFlight *types.TransactionConflictException // a read raced a transaction on the item
	if errors.As(err, &inFlight) {
		return ErrConflict
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, r := range canceled.CancellationReasons {
			if c := aws.ToString(r.Code); c == "ConditionalCheckFailed" || c == "TransactionConflict" {
				return ErrConflict
			}
		}
	}
	return err
}

// GetItem returns one held item by id, or ErrNotFound when absent.
func (s *Store) GetItem(ctx context.Context, gameID, itemID string) (model.Item, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: aws.Bool(true),
		Key:            key(gameID, itemSK(itemID)),
	})
	if err != nil {
		return model.Item{}, err
	}
	if out.Item == nil {
		return model.Item{}, ErrNotFound
	}
	return decodePayload[model.Item](out.Item)
}

// ListItems returns all items a party holds. Non-nil so an empty party encodes
// as [] not null; sorted by id (ULID → creation order).
func (s *Store) ListItems(ctx context.Context, gameID string) ([]model.Item, error) {
	rows, err := s.queryPrefix(ctx, gameID, itemSKPrefix)
	if err != nil {
		return nil, err
	}
	items := make([]model.Item, 0, len(rows))
	for _, r := range rows {
		it, err := decodePayload[model.Item](r)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

// --- Ledger ---

// PutLedger creates one ledger entry under a party. The ledger is append-only,
// so an id that is already taken fails with ErrConflict instead of overwriting
// the entry (and the coins) already there.
func (s *Store) PutLedger(ctx context.Context, gameID string, e model.LedgerEntry) error {
	item, err := withPayload(key(gameID, ledgerSK(e.ID)), e)
	if err != nil {
		return err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           aws.String(s.table),
		Item:                item,
		ConditionExpression: aws.String("attribute_not_exists(pk)"),
	})
	if err != nil {
		return conflictOr(err)
	}
	return nil
}

// ListLedger returns a party's ledger entries, sorted by id (ULID → time order).
func (s *Store) ListLedger(ctx context.Context, gameID string) ([]model.LedgerEntry, error) {
	rows, err := s.queryPrefix(ctx, gameID, ledgerSKPrefix)
	if err != nil {
		return nil, err
	}
	entries := make([]model.LedgerEntry, 0, len(rows))
	for _, r := range rows {
		e, err := decodePayload[model.LedgerEntry](r)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { // by time: EB release ids aren't time-ordered
		if !entries[i].At.Equal(entries[j].At) {
			return entries[i].At.Before(entries[j].At)
		}
		return entries[i].ID < entries[j].ID
	})
	return entries, nil
}

// --- Trades ---

// PutTrade creates or replaces one trade under a party.
func (s *Store) PutTrade(ctx context.Context, gameID string, t model.Trade) error {
	return s.putPayload(ctx, key(gameID, tradeSK(t.ID)), t)
}

// GetTrade returns one trade by id. found=false (nil error) when absent.
func (s *Store) GetTrade(ctx context.Context, gameID, id string) (model.Trade, bool, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: aws.Bool(true),
		Key:            key(gameID, tradeSK(id)),
	})
	if err != nil {
		return model.Trade{}, false, err
	}
	if out.Item == nil {
		return model.Trade{}, false, nil
	}
	t, err := decodePayload[model.Trade](out.Item)
	if err != nil {
		return model.Trade{}, false, err
	}
	return t, true, nil
}

// ResolveTrade reads a trade, lets apply resolve it (reading any items it needs
// through getItem), and writes apply's trade, items and optional ledger entry in
// one DynamoDB transaction. The trade and every item are conditioned on their
// payloads still being the ones read, so a concurrent accept, decline or cancel
// (or an item edit) fails with ErrConflict instead of transferring twice or
// ending "cancelled" after money moved. A trade that moves coins also reads its
// from-owner's trade version row BEFORE apply (so before any balance check apply
// makes) and conditions on and bumps it, so two different trades from one owner
// accepted at once can't both pass a stale cover check: the second gets
// ErrConflict. A missing row is version 0 (no migration). Only trades touch the
// row; other coin paths don't, as balances may already go negative via adjust.
// Created items (the parts split off a lot, nwfu) are written only if their keys
// are new. ErrNotFound when the trade is missing; an error from apply is
// returned unchanged, with nothing written.
func (s *Store) ResolveTrade(ctx context.Context, gameID, tradeID string,
	apply func(t model.Trade, getItem func(id string) (model.Item, error)) (Resolution, error)) (model.Trade, error) {
	read := func(k map[string]types.AttributeValue) (map[string]types.AttributeValue, error) {
		out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.table), Key: k, ConsistentRead: aws.Bool(true)})
		if err != nil {
			return nil, err
		}
		if out.Item == nil {
			return nil, ErrNotFound
		}
		return out.Item, nil
	}
	tradeRaw, err := read(key(gameID, tradeSK(tradeID)))
	if err != nil {
		return model.Trade{}, err
	}
	t, err := decodePayload[model.Trade](tradeRaw)
	if err != nil {
		return model.Trade{}, err
	}
	verKey := key(gameID, tradeVerSK(t.From))
	var verOld types.AttributeValue // nil: no row yet (version 0)
	ver := 0
	if !model.IsZeroCurrency(t.Coins) {
		raw, err := read(verKey)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil:
			return model.Trade{}, err
		default:
			if ver, err = decodePayload[int](raw); err != nil {
				return model.Trade{}, err
			}
			verOld = raw["payload"]
		}
	}
	itemRaw := map[string]types.AttributeValue{} // item id → payload as read
	getItem := func(id string) (model.Item, error) {
		raw, err := read(key(gameID, itemSK(id)))
		if err != nil {
			return model.Item{}, err
		}
		itemRaw[id] = raw["payload"]
		return decodePayload[model.Item](raw)
	}
	res, err := apply(t, getItem)
	if err != nil {
		return model.Trade{}, err
	}
	resolved, items, entry := res.Trade, res.Items, res.Entry

	unchanged := func(k map[string]types.AttributeValue, v any, old types.AttributeValue) (types.TransactWriteItem, error) {
		av, err := withPayload(k, v)
		if err != nil {
			return types.TransactWriteItem{}, err
		}
		return types.TransactWriteItem{Put: &types.Put{
			TableName:                 aws.String(s.table),
			Item:                      av,
			ConditionExpression:       aws.String("payload = :old"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": old},
		}}, nil
	}
	put, err := unchanged(key(gameID, tradeSK(tradeID)), resolved, tradeRaw["payload"])
	if err != nil {
		return model.Trade{}, err
	}
	puts := []types.TransactWriteItem{put}
	for _, it := range items {
		old, ok := itemRaw[it.ID]
		if !ok {
			return model.Trade{}, fmt.Errorf("store: trade item %s was not read through getItem", it.ID)
		}
		put, err := unchanged(key(gameID, itemSK(it.ID)), it, old)
		if err != nil {
			return model.Trade{}, err
		}
		puts = append(puts, put)
	}
	for _, it := range res.Created {
		av, err := withPayload(key(gameID, itemSK(it.ID)), it)
		if err != nil {
			return model.Trade{}, err
		}
		puts = append(puts, types.TransactWriteItem{Put: &types.Put{
			TableName:           aws.String(s.table),
			Item:                av,
			ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
	}
	if entry != nil {
		av, err := withPayload(key(gameID, ledgerSK(entry.ID)), *entry)
		if err != nil {
			return model.Trade{}, err
		}
		puts = append(puts, types.TransactWriteItem{Put: &types.Put{
			TableName:           aws.String(s.table),
			Item:                av,
			ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
		if model.IsZeroCurrency(t.Coins) {
			return model.Trade{}, fmt.Errorf("store: trade %s wrote a ledger entry but moves no coins", tradeID)
		}
		if verOld == nil {
			av, err := withPayload(verKey, ver+1)
			if err != nil {
				return model.Trade{}, err
			}
			puts = append(puts, types.TransactWriteItem{Put: &types.Put{
				TableName:           aws.String(s.table),
				Item:                av,
				ConditionExpression: aws.String("attribute_not_exists(pk)"),
			}})
		} else {
			put, err := unchanged(verKey, ver+1, verOld)
			if err != nil {
				return model.Trade{}, err
			}
			puts = append(puts, put)
		}
	}
	if _, err := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: puts}); err != nil {
		return model.Trade{}, conflictOr(err)
	}
	return resolved, nil
}

// Resolution is what ResolveTrade's apply decides: the trade as resolved, the
// existing items it changes, any new items (split-off parts), and an optional
// ledger entry.
type Resolution struct {
	Trade   model.Trade
	Items   []model.Item
	Created []model.Item
	Entry   *model.LedgerEntry
}

// ListTrades returns a party's trades, sorted by id (ULID → creation order).
// Non-nil so an empty party encodes as [] not null.
func (s *Store) ListTrades(ctx context.Context, gameID string) ([]model.Trade, error) {
	rows, err := s.queryPrefix(ctx, gameID, tradeSKPrefix)
	if err != nil {
		return nil, err
	}
	trades := make([]model.Trade, 0, len(rows))
	for _, r := range rows {
		t, err := decodePayload[model.Trade](r)
		if err != nil {
			return nil, err
		}
		trades = append(trades, t)
	}
	sort.Slice(trades, func(i, j int) bool { return trades[i].ID < trades[j].ID })
	return trades, nil
}

// GetLedgerEntry fetches a ledger entry by id (any kind), for idempotency checks
// on client-supplied-id currency moves. found=false when absent.
func (s *Store) GetLedgerEntry(ctx context.Context, gameID, id string) (model.LedgerEntry, bool, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		ConsistentRead: aws.Bool(true),
		Key:            key(gameID, ledgerSK(id)),
	})
	if err != nil {
		return model.LedgerEntry{}, false, err
	}
	if out.Item == nil {
		return model.LedgerEntry{}, false, nil
	}
	e, err := decodePayload[model.LedgerEntry](out.Item)
	if err != nil {
		return model.LedgerEntry{}, false, err
	}
	return e, true, nil
}
