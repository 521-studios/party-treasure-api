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

// Adoption is what one Adopt transaction writes.
type Adoption struct {
	Old        model.PartyMeta    // the META as read; the write requires it unchanged
	Meta       model.PartyMeta    // the META to write (linked, relinking)
	Characters []model.Character  // every roster row, rewritten (linked_to / npc)
	Entry      *model.LedgerEntry // the relink coin move, if anyone held coins
	InviteHash string             // the live invite's hash, deleted with it ("" = none)
}

// maxAdoptRows keeps Adopt inside DynamoDB's 100-item transaction limit.
const maxAdoptRows = 90

// ErrTooBig is Adopt's refusal for a roster too large for one transaction.
var ErrTooBig = errors.New("too many characters to adopt in one step")

// Adopt links a stub to its game in one transaction: the GAME# pointer (only if
// absent), the META (only if unchanged), the roster, the relink ledger entry and
// the invite's removal. Any lost condition is ErrConflict.
func (s *Store) Adopt(ctx context.Context, a Adoption) error {
	if len(a.Characters)+6 > maxAdoptRows {
		return ErrTooBig
	}
	id := a.Meta.ID
	ptr, err := withPayload(gameKey(a.Meta.LetsRollGameID), gamePointer{id})
	if err != nil {
		return err
	}
	oldMeta, err := withPayload(key(id, metaSK), a.Old)
	if err != nil {
		return err
	}
	meta, err := withPayload(key(id, metaSK), a.Meta)
	if err != nil {
		return err
	}
	t := aws.String(s.table)
	tx := []types.TransactWriteItem{
		{Put: &types.Put{TableName: t, Item: ptr, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		{Put: &types.Put{TableName: t, Item: meta, ConditionExpression: aws.String("payload = :old"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": oldMeta["payload"]}}},
	}
	for _, c := range a.Characters {
		it, err := withPayload(key(id, charSK(c.ID)), c)
		if err != nil {
			return err
		}
		tx = append(tx, types.TransactWriteItem{Put: &types.Put{TableName: t, Item: it}})
	}
	if a.Entry != nil {
		it, err := withPayload(key(id, ledgerSK(a.Entry.ID)), *a.Entry)
		if err != nil {
			return err
		}
		tx = append(tx, types.TransactWriteItem{Put: &types.Put{TableName: t, Item: it, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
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
