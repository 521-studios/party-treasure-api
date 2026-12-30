package store

// Deleted parties (5c66): deleting a stub hides it, and PurgeAfter later the
// purge job erases it. Rows:
//
//	PARTY#<id> / META                    DeletedAt set: GetMeta answers ErrNotFound
//	PURGE / <deleted_at>#<id>            the purge job's queue, oldest first
//
// Nothing else changes on delete, so a restore only clears DeletedAt and the marker.

import (
	"context"
	"errors"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// PurgeAfter is how long a deleted party can be restored before the purge erases it.
const PurgeAfter = 30 * 24 * time.Hour

// ErrDeleted is PriorCreate's answer when the party a create made has since been deleted.
var ErrDeleted = errors.New("party deleted")

const purgePK = "PURGE"

// purgeKey's sk sorts by deletion time: at is UTC, whole seconds, fixed width.
func purgeKey(at time.Time, partyID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: purgePK},
		"sk": &types.AttributeValueMemberS{Value: at.UTC().Format(time.RFC3339) + "#" + partyID},
	}
}

// SetDeleted hides a party (at != nil) or restores it (at == nil): META's
// DeletedAt and the PURGE marker change together, and only if META is unchanged
// since check passed it. check sees the party as stored, hidden or not.
func (s *Store) SetDeleted(ctx context.Context, partyID string, at *time.Time, check func(model.PartyMeta) error) (model.PartyMeta, error) {
	cur, err := s.getPayload(ctx, key(partyID, metaSK))
	if err != nil {
		return model.PartyMeta{}, err
	}
	m, err := decodePayload[model.PartyMeta](cur)
	if err != nil {
		return model.PartyMeta{}, err
	}
	if err := check(m); err != nil {
		return model.PartyMeta{}, err
	}
	t := aws.String(s.table)
	var marker types.TransactWriteItem
	if at != nil {
		when := at.UTC().Truncate(time.Second)
		m.DeletedAt = &when
		marker.Put = &types.Put{TableName: t, Item: purgeKey(when, partyID), ConditionExpression: aws.String("attribute_not_exists(pk)")}
	} else {
		if m.DeletedAt == nil {
			return m, nil
		}
		marker.Delete = &types.Delete{TableName: t, Key: purgeKey(*m.DeletedAt, partyID)}
		m.DeletedAt = nil
	}
	meta, err := withPayload(key(partyID, metaSK), m)
	if err != nil {
		return model.PartyMeta{}, err
	}
	_, err = s.db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: t, Item: meta, ConditionExpression: aws.String("payload = :old"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": cur["payload"]}}},
		marker,
	}})
	if err != nil {
		return model.PartyMeta{}, conflictOr(err)
	}
	return m, nil
}

// ListDeletedParties returns the hidden parties sub GMs that can still be
// restored (deleted less than PurgeAfter before now). Only forget.go hides a
// linked party, to erase it, so those never come back.
func (s *Store) ListDeletedParties(ctx context.Context, sub string, now time.Time) ([]model.PartyMeta, error) {
	rows, err := s.queryPK(ctx, "USER#"+sub, "PARTY#")
	if err != nil {
		return nil, err
	}
	out := []model.PartyMeta{}
	for _, r := range rows {
		id := r["sk"].(*types.AttributeValueMemberS).Value[len("PARTY#"):]
		m, err := s.GetMetaIncludingDeleted(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if m.DeletedAt != nil && m.LetsRollGameID == "" && m.GMSub == sub && now.Before(m.DeletedAt.Add(PurgeAfter)) {
			out = append(out, m)
		}
	}
	return out, nil
}
