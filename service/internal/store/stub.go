package store

// Stub parties (modules-and-parties.md, "The stub"): a party PT owns, with no
// lets-roll game. Rows:
//
//	PARTY#<id> / META          the party (model.PartyMeta)
//	PARTY#<id> / CHAR#<ulid>   its local roster (model.Character)
//	USER#<sub> / PARTY#<id>    "my parties": written for the GM and for each
//	                           player who claims a character, so listing them
//	                           is one query with no index.
//	USER#<sub> / CREATE#<k>    the party a create with client_ulid k made, so a
//	                           retry returns it. Stub ids are server-made ULIDs:
//	                           a client-chosen id could equal a lets-roll game
//	                           id and take over that legacy party.

import (
	"context"
	"errors"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	metaSK       = "META"
	charSKPrefix = "CHAR#"
)

func charSK(id string) string { return charSKPrefix + id }

func userKey(sub, partyID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "USER#" + sub},
		"sk": &types.AttributeValueMemberS{Value: partyPK(partyID)},
	}
}

func createKey(sub, clientULID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "USER#" + sub},
		"sk": &types.AttributeValueMemberS{Value: "CREATE#" + clientULID},
	}
}

func (s *Store) getPayload(ctx context.Context, k map[string]types.AttributeValue) (map[string]types.AttributeValue, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.table), Key: k, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, conflictOr(err)
	}
	if out.Item == nil {
		return nil, ErrNotFound
	}
	return out.Item, nil
}

// GetMeta returns a party's META, or ErrNotFound for a legacy (lets-roll) party
// or a deleted (hidden) one: every read path comes through here, so a hidden
// party is gone to all of them (5c66). Only delete, restore, the deleted list
// and the purge use GetMetaIncludingDeleted.
func (s *Store) GetMeta(ctx context.Context, partyID string) (model.PartyMeta, error) {
	m, err := s.GetMetaIncludingDeleted(ctx, partyID)
	if err == nil && m.DeletedAt != nil {
		return model.PartyMeta{}, ErrNotFound
	}
	return m, err
}

// GetMetaIncludingDeleted is GetMeta that also returns a hidden party.
func (s *Store) GetMetaIncludingDeleted(ctx context.Context, partyID string) (model.PartyMeta, error) {
	it, err := s.getPayload(ctx, key(partyID, metaSK))
	if err != nil {
		return model.PartyMeta{}, err
	}
	return decodePayload[model.PartyMeta](it)
}

// CreateParty writes a stub's META, its GM's "my parties" row and the
// client_ulid row together. A retried create (same GM, same client_ulid)
// returns the party it made the first time, with created=false.
func (s *Store) CreateParty(ctx context.Context, p model.PartyMeta, clientULID string) (model.PartyMeta, bool, error) {
	meta, err := withPayload(key(p.ID, metaSK), p)
	if err != nil {
		return model.PartyMeta{}, false, err
	}
	mine, err := withPayload(userKey(p.GMSub, p.ID), struct{}{})
	if err != nil {
		return model.PartyMeta{}, false, err
	}
	made, err := withPayload(createKey(p.GMSub, clientULID), struct {
		PartyID string `json:"party_id"`
	}{p.ID})
	if err != nil {
		return model.PartyMeta{}, false, err
	}
	notExists := aws.String("attribute_not_exists(pk)")
	_, err = s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(s.table), Item: meta, ConditionExpression: notExists}},
		{Put: &types.Put{TableName: aws.String(s.table), Item: made, ConditionExpression: notExists}},
		{Put: &types.Put{TableName: aws.String(s.table), Item: mine}},
	}})
	if err == nil {
		return p, true, nil
	}
	if err = conflictOr(err); !errors.Is(err, ErrConflict) {
		return model.PartyMeta{}, false, err
	}
	cur, err := s.PriorCreate(ctx, p.GMSub, clientULID)
	if errors.Is(err, ErrNotFound) { // lost to a concurrent write that isn't ours to replay
		return model.PartyMeta{}, false, ErrConflict
	}
	if err != nil {
		return model.PartyMeta{}, false, err
	}
	return cur, false, nil
}

// PriorCreate returns the party sub already made with clientULID, or ErrNotFound.
func (s *Store) PriorCreate(ctx context.Context, sub, clientULID string) (model.PartyMeta, error) {
	row, err := s.getPayload(ctx, createKey(sub, clientULID))
	if err != nil {
		return model.PartyMeta{}, err
	}
	prior, err := decodePayload[struct {
		PartyID string `json:"party_id"`
	}](row)
	if err != nil {
		return model.PartyMeta{}, err
	}
	m, err := s.GetMetaIncludingDeleted(ctx, prior.PartyID)
	if err == nil && m.DeletedAt != nil {
		return model.PartyMeta{}, ErrDeleted
	}
	return m, err
}

// ListUserParties returns the stub parties sub is GM or a player of.
// ponytail: one GetItem per party; fine for a person's handful of parties.
func (s *Store) ListUserParties(ctx context.Context, sub string) ([]model.PartyMeta, error) {
	rows, err := s.queryPK(ctx, "USER#"+sub, "PARTY#")
	if err != nil {
		return nil, err
	}
	out := make([]model.PartyMeta, 0, len(rows))
	for _, r := range rows {
		id := r["sk"].(*types.AttributeValueMemberS).Value[len("PARTY#"):]
		m, err := s.GetMeta(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// ListCharacters returns a stub party's local roster, in id (creation) order.
func (s *Store) ListCharacters(ctx context.Context, partyID string) ([]model.Character, error) {
	rows, err := s.queryPrefix(ctx, partyID, charSKPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]model.Character, 0, len(rows))
	for _, r := range rows {
		c, err := decodePayload[model.Character](r)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// CreateCharacter adds c to the roster. A retry with the same id and name
// returns the existing character with created=false; another name under that
// id is ErrConflict.
func (s *Store) CreateCharacter(ctx context.Context, partyID string, c model.Character) (model.Character, bool, error) {
	it, err := withPayload(key(partyID, charSK(c.ID)), c)
	if err != nil {
		return model.Character{}, false, err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(s.table), Item: it, ConditionExpression: aws.String("attribute_not_exists(pk)")})
	if err == nil {
		return c, true, nil
	}
	if err = conflictOr(err); !errors.Is(err, ErrConflict) {
		return model.Character{}, false, err
	}
	cur, err := s.getPayload(ctx, key(partyID, charSK(c.ID)))
	if errors.Is(err, ErrNotFound) {
		return model.Character{}, false, ErrConflict
	}
	if err != nil {
		return model.Character{}, false, err
	}
	got, err := decodePayload[model.Character](cur)
	if err != nil {
		return model.Character{}, false, err
	}
	if got.Name != c.Name || got.NPC != c.NPC {
		return model.Character{}, false, ErrConflict
	}
	return got, false, nil
}

// UpdateCharacter applies apply to a character and writes it only if it is
// still the one read (ErrConflict otherwise). ErrNotFound when it's missing.
func (s *Store) UpdateCharacter(ctx context.Context, partyID, id string, apply func(model.Character) (model.Character, error)) (model.Character, error) {
	cur, err := s.getPayload(ctx, key(partyID, charSK(id)))
	if err != nil {
		return model.Character{}, err
	}
	c, err := decodePayload[model.Character](cur)
	if err != nil {
		return model.Character{}, err
	}
	if c, err = apply(c); err != nil {
		return model.Character{}, err
	}
	c.ID = id
	it, err := withPayload(key(partyID, charSK(id)), c)
	if err != nil {
		return model.Character{}, err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table), Item: it,
		ConditionExpression:       aws.String("payload = :old"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":old": cur["payload"]},
	})
	if err != nil {
		return model.Character{}, conflictOr(err)
	}
	return c, nil
}
