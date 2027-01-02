package store

// Invite links and claiming (modules-and-parties.md, "The stub"). Rows:
//
//	PARTY#<id> / INVITE        the party's one live link (model.PartyInvite)
//	INVITE#<sha256> / INVITE   the same, found by the token's hash
//
// A player's USER#<sub> / PARTY#<id> row lists the characters they hold there
// (membership). Claim and unclaim write it in the same transaction as the
// character, conditioned on what they read, so it can't drift from the roster.

import (
	"context"
	"errors"
	"slices"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const inviteSK = "INVITE"

func inviteKey(hash string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "INVITE#" + hash},
		"sk": &types.AttributeValueMemberS{Value: inviteSK},
	}
}

// membership is a USER#<sub> / PARTY#<id> row's payload: the characters sub
// holds in the party. The GM's row has none.
type membership struct {
	Chars []string `json:"chars,omitempty"`
}

func (s *Store) put(it map[string]types.AttributeValue, old types.AttributeValue) types.TransactWriteItem {
	p := &types.Put{TableName: aws.String(s.table), Item: it, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if old != nil {
		p.ConditionExpression = aws.String("payload = :old")
		p.ExpressionAttributeValues = map[string]types.AttributeValue{":old": old}
	}
	return types.TransactWriteItem{Put: p}
}

func (s *Store) del(k map[string]types.AttributeValue, old types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{Delete: &types.Delete{
		TableName: aws.String(s.table), Key: k,
		ConditionExpression:       aws.String("payload = :old"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":old": old},
	}}
}

func (s *Store) transact(ctx context.Context, items ...types.TransactWriteItem) error {
	_, err := s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items})
	if err != nil {
		return conflictOr(err)
	}
	return nil
}

// GetInvite returns a party's live link, or ErrNotFound.
func (s *Store) GetInvite(ctx context.Context, partyID string) (model.PartyInvite, error) {
	it, err := s.getPayload(ctx, key(partyID, inviteSK))
	if err != nil {
		return model.PartyInvite{}, err
	}
	return decodePayload[model.PartyInvite](it)
}

// LookupInvite finds a link by its token's hash, or ErrNotFound.
func (s *Store) LookupInvite(ctx context.Context, hash string) (model.PartyInvite, error) {
	it, err := s.getPayload(ctx, inviteKey(hash))
	if err != nil {
		return model.PartyInvite{}, err
	}
	return decodePayload[model.PartyInvite](it)
}

// PutInvite makes inv the party's link; the old one, if any, stops working.
func (s *Store) PutInvite(ctx context.Context, inv model.PartyInvite) error {
	row, err := withPayload(key(inv.PartyID, inviteSK), inv)
	if err != nil {
		return err
	}
	ptr, err := withPayload(inviteKey(inv.Hash), inv)
	if err != nil {
		return err
	}
	items := []types.TransactWriteItem{s.put(ptr, nil)}
	cur, err := s.getPayload(ctx, key(inv.PartyID, inviteSK))
	switch {
	case errors.Is(err, ErrNotFound):
		items = append(items, s.put(row, nil))
	case err != nil:
		return err
	default:
		old, err := decodePayload[model.PartyInvite](cur)
		if err != nil {
			return err
		}
		items = append(items, s.put(row, cur["payload"]))
		oldPtr, err := s.getPayload(ctx, inviteKey(old.Hash))
		switch {
		case errors.Is(err, ErrNotFound): // already gone: nothing to revoke
		case err != nil:
			return err
		default:
			items = append(items, s.del(inviteKey(old.Hash), oldPtr["payload"]))
		}
	}
	return s.transact(ctx, items...)
}

// DeleteInvite revokes a party's link. ErrNotFound when it has none.
func (s *Store) DeleteInvite(ctx context.Context, partyID string) error {
	cur, err := s.getPayload(ctx, key(partyID, inviteSK))
	if err != nil {
		return err
	}
	inv, err := decodePayload[model.PartyInvite](cur)
	if err != nil {
		return err
	}
	items := []types.TransactWriteItem{s.del(key(partyID, inviteSK), cur["payload"])}
	ptr, err := s.getPayload(ctx, inviteKey(inv.Hash))
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return err
	default:
		items = append(items, s.del(inviteKey(inv.Hash), ptr["payload"]))
	}
	return s.transact(ctx, items...)
}

// withMembership writes charWrite together with sub's membership row, after
// adding (or removing) charID from it. Removing the last character deletes the
// row, unless keep (sub is the GM, who stays a member with none).
func (s *Store) withMembership(ctx context.Context, partyID, sub, charID string, add, keep bool, charWrite types.TransactWriteItem) error {
	var m membership
	cur, err := s.getPayload(ctx, userKey(sub, partyID))
	var old types.AttributeValue
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return err
	default:
		if m, err = decodePayload[membership](cur); err != nil {
			return err
		}
		old = cur["payload"]
	}
	m.Chars = slices.DeleteFunc(m.Chars, func(id string) bool { return id == charID })
	if add {
		m.Chars = append(m.Chars, charID)
	}
	if !add && len(m.Chars) == 0 && !keep {
		if old == nil {
			return s.transact(ctx, charWrite)
		}
		return s.transact(ctx, charWrite, s.del(userKey(sub, partyID), old))
	}
	row, err := withPayload(userKey(sub, partyID), m)
	if err != nil {
		return err
	}
	return s.transact(ctx, charWrite, s.put(row, old))
}

// Claimable reads a character sub may claim, or already holds, and its row. One
// someone else holds is ErrConflict.
func (s *Store) Claimable(ctx context.Context, partyID, id, sub string) (model.Character, map[string]types.AttributeValue, error) {
	cur, err := s.getPayload(ctx, key(partyID, charSK(id)))
	if err != nil {
		return model.Character{}, nil, err
	}
	c, err := decodePayload[model.Character](cur)
	if err != nil {
		return model.Character{}, nil, err
	}
	switch {
	case c.OwnerSub == sub:
		return c, cur, nil
	case c.NPC:
		return model.Character{}, nil, ErrNotFound // not offered by the link, so not there
	case c.OwnerSub != "":
		return model.Character{}, nil, ErrConflict
	}
	return c, cur, nil
}

// ClaimCharacter gives an unowned character to sub. Claiming one sub already
// holds returns it unchanged; one someone else holds is ErrConflict.
func (s *Store) ClaimCharacter(ctx context.Context, partyID, id, sub string) (model.Character, error) {
	c, cur, err := s.Claimable(ctx, partyID, id, sub)
	if err != nil || c.OwnerSub == sub {
		return c, err
	}
	c.OwnerSub = sub
	it, err := withPayload(key(partyID, charSK(id)), c)
	if err != nil {
		return model.Character{}, err
	}
	if err := s.withMembership(ctx, partyID, sub, id, true, false, s.put(it, cur["payload"])); err != nil {
		return model.Character{}, err
	}
	return c, nil
}

// AddOwnCharacter adds a character that c.OwnerSub plays. A retry (same id,
// name and owner) returns it with created=false; any other reuse of the id is
// ErrConflict.
func (s *Store) AddOwnCharacter(ctx context.Context, partyID string, c model.Character) (model.Character, bool, error) {
	it, err := withPayload(key(partyID, charSK(c.ID)), c)
	if err != nil {
		return model.Character{}, false, err
	}
	err = s.withMembership(ctx, partyID, c.OwnerSub, c.ID, true, false, s.put(it, nil))
	if err == nil {
		return c, true, nil
	}
	if !errors.Is(err, ErrConflict) {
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
	if got != c {
		return model.Character{}, false, ErrConflict
	}
	return got, false, nil
}

// UnclaimCharacter makes a character unowned again (the player left it). The
// player's membership row goes with their last character, unless they're the GM.
// A non-empty owner must still hold it (ErrConflict otherwise): the caller was
// authorised as that owner, and someone else may have claimed it since.
func (s *Store) UnclaimCharacter(ctx context.Context, partyID, id, owner string) (model.Character, error) {
	meta, err := s.GetMeta(ctx, partyID)
	if err != nil {
		return model.Character{}, err
	}
	cur, err := s.getPayload(ctx, key(partyID, charSK(id)))
	if err != nil {
		return model.Character{}, err
	}
	c, err := decodePayload[model.Character](cur)
	if err != nil {
		return model.Character{}, err
	}
	prev := c.OwnerSub
	if owner != "" && prev != owner {
		return model.Character{}, ErrConflict
	}
	if prev == "" {
		return c, nil
	}
	c.OwnerSub = ""
	it, err := withPayload(key(partyID, charSK(id)), c)
	if err != nil {
		return model.Character{}, err
	}
	if err := s.withMembership(ctx, partyID, prev, id, false, prev == meta.GMSub, s.put(it, cur["payload"])); err != nil {
		return model.Character{}, err
	}
	return c, nil
}
