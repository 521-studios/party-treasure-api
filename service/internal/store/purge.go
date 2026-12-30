package store

// The purge (5c66): erases a deleted party PurgeAfter after its delete. Its
// queue is the PURGE partition deleted.go writes; each party goes in this order,
// so a purge that stops part-way is finished by the next run:
//  1. the rows that point at it: USER#<sub> / PARTY#<id> for its GM and every
//     claiming player, the GM's CREATE# row for it, its INVITE#<hash> pointer;
//  2. its partition (META last, so step 1 can still find the subs);
//  3. its PURGE marker.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// PurgeDue is one queued purge.
type PurgeDue struct {
	PartyID string
	sk      string
}

// PurgeCounts is what one purge erased, by row kind: the partition's rows by
// sk prefix (ITEM, LEDGER, CHAR, META, …) plus the "USER" and "INVITE_HASH" rows that point at it.
type PurgeCounts map[string]int

// DuePurges lists the parties deleted PurgeAfter or more before now, oldest first.
func (s *Store) DuePurges(ctx context.Context, now time.Time) ([]PurgeDue, error) {
	rows, err := s.queryPK(ctx, purgePK, "")
	if err != nil {
		return nil, err
	}
	cutoff := now.Add(-PurgeAfter).UTC().Format(time.RFC3339)
	var out []PurgeDue
	for _, r := range rows {
		sk := r["sk"].(*types.AttributeValueMemberS).Value
		at, id, ok := strings.Cut(sk, "#")
		if ok && at <= cutoff {
			out = append(out, PurgeDue{PartyID: id, sk: sk})
		}
	}
	return out, nil
}

// PurgeParty erases one due party and its marker. A party that's no longer
// deleted (or not yet due) only loses its marker: the purge never erases a live party.
func (s *Store) PurgeParty(ctx context.Context, d PurgeDue, now time.Time) (PurgeCounts, error) {
	n := PurgeCounts{}
	m, err := s.GetMetaIncludingDeleted(ctx, d.PartyID)
	switch {
	case errors.Is(err, ErrNotFound): // a past run got as far as META: finish the partition and marker
	case err != nil:
		return n, err
	case m.DeletedAt == nil || now.Before(m.DeletedAt.Add(PurgeAfter)):
		return n, s.deleteRow(ctx, map[string]types.AttributeValue{
			"pk": &types.AttributeValueMemberS{Value: purgePK}, "sk": &types.AttributeValueMemberS{Value: d.sk},
		})
	}
	return s.erase(ctx, d, m)
}

// erase removes a party and everything that points at it, in the order above.
// m is its META; the zero value for a party that has none.
func (s *Store) erase(ctx context.Context, d PurgeDue, m model.PartyMeta) (PurgeCounts, error) {
	n := PurgeCounts{}
	rows, err := s.queryPrefix(ctx, d.PartyID, "")
	if err != nil {
		return n, err
	}
	subs := map[string]bool{}
	if m.GMSub != "" {
		subs[m.GMSub] = true
	}
	hasMeta := false
	for _, r := range rows {
		sk := r["sk"].(*types.AttributeValueMemberS).Value
		switch {
		case sk == metaSK:
			hasMeta = true
		case strings.HasPrefix(sk, charSKPrefix):
			if c, err := decodePayload[model.Character](r); err == nil && c.OwnerSub != "" {
				subs[c.OwnerSub] = true
			}
		case sk == inviteSK:
			if inv, err := decodePayload[model.PartyInvite](r); err == nil && inv.Hash != "" {
				if err := s.deleteRow(ctx, inviteKey(inv.Hash)); err != nil {
					return n, err
				}
				n["INVITE_HASH"]++
			}
		}
	}
	for sub := range subs {
		if err := s.deleteRow(ctx, userKey(sub, d.PartyID)); err != nil {
			return n, err
		}
		n["USER"]++
	}
	if m.GMSub != "" {
		made, err := s.queryPK(ctx, "USER#"+m.GMSub, "CREATE#")
		if err != nil {
			return n, err
		}
		for _, r := range made {
			if p, err := decodePayload[struct {
				PartyID string `json:"party_id"`
			}](r); err == nil && p.PartyID == d.PartyID {
				if err := s.deleteRow(ctx, map[string]types.AttributeValue{"pk": r["pk"], "sk": r["sk"]}); err != nil {
					return n, err
				}
				n["USER"]++
			}
		}
	}
	if m.LetsRollGameID != "" { // only a forgotten person's party can be linked (forget.go)
		if err := s.deleteRow(ctx, gameKey(m.LetsRollGameID)); err != nil {
			return n, err
		}
		n["GAME"]++
	}
	for _, r := range rows {
		sk := r["sk"].(*types.AttributeValueMemberS).Value
		if sk == metaSK {
			continue
		}
		if err := s.deleteRow(ctx, map[string]types.AttributeValue{"pk": r["pk"], "sk": r["sk"]}); err != nil {
			return n, err
		}
		kind, _, _ := strings.Cut(sk, "#")
		n[kind]++
	}
	if hasMeta {
		if err := s.deleteRow(ctx, key(d.PartyID, metaSK)); err != nil {
			return n, err
		}
		n[metaSK]++
	}
	if d.sk == "" { // never hidden, so never queued
		return n, nil
	}
	return n, s.deleteRow(ctx, map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: purgePK}, "sk": &types.AttributeValueMemberS{Value: d.sk},
	})
}

func (s *Store) deleteRow(ctx context.Context, k map[string]types.AttributeValue) error {
	_, err := s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(s.table), Key: k})
	return err
}
