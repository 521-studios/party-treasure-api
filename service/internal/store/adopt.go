package store

// Adoption (modules-and-parties.md, "Adoption"; 32oq.3): a stub joins a lets-roll
// game. One party per game: GAME#<game_id> / GAME points at the party, written
// only if absent, so a game resolves to at most one party.
//
//	GAME#<game_id> / GAME      { party_id }

import (
	"context"
	"errors"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func gameKey(gameID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "GAME#" + gameID},
		"sk": &types.AttributeValueMemberS{Value: "GAME"},
	}
}

type gamePointer struct {
	PartyID string `json:"party_id"`
}

// AdoptedParty returns the party a lets-roll game was adopted into, or
// ErrNotFound when it has none.
func (s *Store) AdoptedParty(ctx context.Context, gameID string) (string, error) {
	it, err := s.getPayload(ctx, gameKey(gameID))
	if err != nil {
		return "", err
	}
	p, err := decodePayload[gamePointer](it)
	return p.PartyID, err
}

// HasPartyData reports whether the legacy partition PARTY#<id> holds any row.
func (s *Store) HasPartyData(ctx context.Context, partyID string) (bool, error) {
	out, err := s.db.Query(ctx, &dynamodb.QueryInput{
		TableName:                 aws.String(s.table),
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: partyPK(partyID)}},
		Limit:                     aws.Int32(1),
	})
	if err != nil {
		return false, err
	}
	return len(out.Items) > 0, nil
}

// GameInUse reports whether a lets-roll game has anything here: a party linked to
// it, or any row of its own. Opening a game's page writes none.
func (s *Store) GameInUse(ctx context.Context, gameID string) (bool, error) {
	_, err := s.AdoptedParty(ctx, gameID)
	if errors.Is(err, ErrNotFound) {
		return s.HasPartyData(ctx, gameID)
	}
	return err == nil, err
}

// Adoption is what one Adopt transaction writes. Old and OldCharacters are the
// rows as read: the write requires them unchanged.
type Adoption struct {
	Old, Meta                 model.PartyMeta
	OldCharacters, Characters []model.Character // same order
	InviteHash                string            // "" = no live invite
}

// maxAdoptRows keeps Adopt inside DynamoDB's 100-item transaction limit.
const maxAdoptRows = 90

// ErrTooBig is Adopt's refusal for a roster too large for one transaction.
var ErrTooBig = errors.New("too many characters to adopt in one step")

// Adopt links a stub to its game in one transaction: the GAME# pointer (only if
// absent), the META and every roster row (only if unchanged) and the invite's
// removal. Any lost condition is ErrConflict.
func (s *Store) Adopt(ctx context.Context, a Adoption) error {
	if len(a.Characters)+4 > maxAdoptRows {
		return ErrTooBig
	}
	id := a.Meta.ID
	ptr, err := withPayload(gameKey(a.Meta.LetsRollGameID), gamePointer{id})
	if err != nil {
		return err
	}
	t := aws.String(s.table)
	tx := []types.TransactWriteItem{{Put: &types.Put{TableName: t, Item: ptr, ConditionExpression: aws.String("attribute_not_exists(pk)")}}}
	put := func(k map[string]types.AttributeValue, old, cur any) error {
		o, err := withPayload(k, old)
		if err != nil {
			return err
		}
		was := o["payload"] // withPayload fills k in place: read it before the next call
		it, err := withPayload(k, cur)
		if err != nil {
			return err
		}
		tx = append(tx, types.TransactWriteItem{Put: &types.Put{TableName: t, Item: it, ConditionExpression: aws.String("payload = :old"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": was}}})
		return nil
	}
	if err := put(key(id, metaSK), a.Old, a.Meta); err != nil {
		return err
	}
	for i, c := range a.Characters {
		if err := put(key(id, charSK(c.ID)), a.OldCharacters[i], c); err != nil {
			return err
		}
	}
	if a.InviteHash != "" {
		tx = append(tx,
			types.TransactWriteItem{Delete: &types.Delete{TableName: t, Key: key(id, inviteSK)}},
			types.TransactWriteItem{Delete: &types.Delete{TableName: t, Key: inviteKey(a.InviteHash)}})
	}
	_, err = s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: tx})
	return conflictOr(err)
}

// UpdateMeta applies apply to a party's META and writes it only if unchanged
// since the read (ErrConflict otherwise).
func (s *Store) UpdateMeta(ctx context.Context, partyID string, apply func(model.PartyMeta) model.PartyMeta) (model.PartyMeta, error) {
	cur, err := s.getPayload(ctx, key(partyID, metaSK))
	if err != nil {
		return model.PartyMeta{}, err
	}
	m, err := decodePayload[model.PartyMeta](cur)
	if err != nil {
		return model.PartyMeta{}, err
	}
	m = apply(m)
	it, err := withPayload(key(partyID, metaSK), m)
	if err != nil {
		return model.PartyMeta{}, err
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table), Item: it,
		ConditionExpression:       aws.String("payload = :old"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":old": cur["payload"]},
	})
	if err != nil {
		return model.PartyMeta{}, conflictOr(err)
	}
	return m, nil
}
