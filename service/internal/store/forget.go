package store

// Forgetting a person (oh8o9.3.5; 521-architect delete-my-data.md). A sub is
// stored in three places: META's gm_sub, CHAR#'s owner_sub and the USER#<sub>
// partition. Items, trades and the ledger name characters, never people.
//
// gm_sub doesn't say who runs a linked party: it stays as it was at adoption
// when the game changes hands, and a legacy party has no META. So linked
// parties are erased only by the ids of the games Let's Roll deleted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Person is what the table holds about one sub.
type Person struct {
	Sub        string
	Parties    []PersonParty // erased: their own with no game, and the deleted games'
	Linked     []PersonParty // other linked parties whose META names them: kept, without the name
	Characters []PersonCharacter
	UserRows   int
	// Rows is everything above as stored, less other people's subs: the person's copy.
	Rows []PersonRow
}

type PersonParty struct {
	ID, GameID string // GameID "" = no Let's Roll game
	// members are the USER#<sub> partitions with a row for it. Adoption takes the
	// subs off the roster but leaves these, so the roster can't lead to them.
	members []string
}

// PersonCharacter is one they play in a party that stays.
type PersonCharacter struct{ PartyID, ID string }

type PersonRow struct {
	PK      string          `json:"pk"`
	SK      string          `json:"sk"`
	Payload json.RawMessage `json:"payload"`
}

// Person finds everything about sub. games are the ids of the games Let's Roll
// deleted with them.
// ponytail: a full-table scan; it's run by hand a few times a year.
func (s *Store) Person(ctx context.Context, db dynamodb.ScanAPIClient, sub string, games []string) (Person, error) {
	p := Person{Sub: sub}
	var userRows, linkedRows, charRows []map[string]types.AttributeValue
	erase := map[string]bool{}
	members := map[string][]string{} // PARTY#<id> → USER#<sub>
	pages := dynamodb.NewScanPaginator(db, &dynamodb.ScanInput{
		TableName:        aws.String(s.table),
		ConsistentRead:   aws.Bool(true),
		FilterExpression: aws.String("pk = :user OR sk = :meta OR begins_with(sk, :char) OR begins_with(sk, :party)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":user":  &types.AttributeValueMemberS{Value: "USER#" + sub},
			":meta":  &types.AttributeValueMemberS{Value: metaSK},
			":char":  &types.AttributeValueMemberS{Value: charSKPrefix},
			":party": &types.AttributeValueMemberS{Value: "PARTY#"},
		},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return Person{}, fmt.Errorf("store: scan: %w", err)
		}
		for _, r := range page.Items {
			pk, sk := keyOf(r)
			if strings.HasPrefix(sk, "PARTY#") {
				members[sk] = append(members[sk], pk)
			}
			switch {
			case pk == "USER#"+sub:
				userRows = append(userRows, r)
			case strings.HasPrefix(sk, "PARTY#"): // someone else's
			case sk == metaSK:
				m, err := decodePayload[model.PartyMeta](r)
				if err != nil {
					return Person{}, fmt.Errorf("%s %s: %w", pk, sk, err)
				}
				pp := PersonParty{ID: pk[len("PARTY#"):], GameID: m.LetsRollGameID}
				switch {
				case goesWith(m, sub, games):
					p.Parties = append(p.Parties, pp)
					erase[pk] = true
				case m.GMSub == sub:
					p.Linked = append(p.Linked, pp)
					linkedRows = append(linkedRows, r)
				}
			default:
				c, err := decodePayload[model.Character](r)
				if err != nil {
					return Person{}, fmt.Errorf("%s %s: %w", pk, sk, err)
				}
				if c.OwnerSub == sub {
					charRows = append(charRows, r)
				}
			}
		}
	}
	for _, g := range games { // legacy parties: the game's id is the party's, and there's no META
		rows, err := s.queryPrefix(ctx, g, "")
		if err != nil {
			return Person{}, err
		}
		if len(rows) > 0 && !erase[partyPK(g)] {
			if slices.ContainsFunc(rows, func(r map[string]types.AttributeValue) bool { _, sk := keyOf(r); return sk == metaSK }) {
				return Person{}, fmt.Errorf("store: %s is a party's id, not a Let's Roll game's", g)
			}
			p.Parties = append(p.Parties, PersonParty{ID: g, GameID: g})
			erase[partyPK(g)] = true
		}
	}

	for i, pp := range p.Parties {
		p.Parties[i].members = members[partyPK(pp.ID)]
		rows, err := s.queryPrefix(ctx, pp.ID, "")
		if err != nil {
			return Person{}, err
		}
		if err := p.addRows(rows); err != nil {
			return Person{}, err
		}
	}
	charRows = slices.DeleteFunc(charRows, func(r map[string]types.AttributeValue) bool { pk, _ := keyOf(r); return erase[pk] })
	for _, r := range charRows {
		pk, sk := keyOf(r)
		p.Characters = append(p.Characters, PersonCharacter{pk[len("PARTY#"):], sk[len(charSKPrefix):]})
	}
	p.UserRows = len(userRows)
	return p, p.addRows(slices.Concat(linkedRows, charRows, userRows))
}

// goesWith reports whether the party m goes when sub does.
func goesWith(m model.PartyMeta, sub string, games []string) bool {
	if m.LetsRollGameID == "" {
		return m.GMSub == sub
	}
	return slices.Contains(games, m.LetsRollGameID)
}

func (p *Person) addRows(rows []map[string]types.AttributeValue) error {
	for _, r := range rows {
		pk, sk := keyOf(r)
		m, err := decodePayload[map[string]json.RawMessage](r)
		if err != nil {
			return fmt.Errorf("%s %s: %w", pk, sk, err)
		}
		for _, k := range []string{"gm_sub", "owner_sub"} {
			var who string
			if json.Unmarshal(m[k], &who) != nil || who != p.Sub {
				delete(m, k)
			}
		}
		payload, err := json.Marshal(m)
		if err != nil {
			return err
		}
		p.Rows = append(p.Rows, PersonRow{pk, sk, payload})
	}
	return nil
}

// Forget erases p's parties at once, takes their sub off the characters and
// linked parties that stay, and deletes their USER# rows last. After a failure,
// run it again from a new Person. ErrConflict: a party changed since p was read.
func (s *Store) Forget(ctx context.Context, p Person, games []string, now time.Time) error {
	for _, pp := range p.Parties {
		if err := s.eraseNow(ctx, pp, p.Sub, games, now); err != nil {
			return fmt.Errorf("store: erase party %s: %w", pp.ID, err)
		}
	}
	for _, c := range p.Characters {
		_, err := s.UpdateCharacter(ctx, c.PartyID, c.ID, func(cur model.Character) (model.Character, error) {
			if cur.OwnerSub == p.Sub {
				cur.OwnerSub = ""
			}
			return cur, nil
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("store: release character %s of party %s: %w", c.ID, c.PartyID, err)
		}
	}
	for _, pp := range p.Linked {
		_, err := s.UpdateMeta(ctx, pp.ID, func(m model.PartyMeta) model.PartyMeta {
			if m.GMSub == p.Sub {
				m.GMSub = ""
			}
			return m
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("store: clear the GM of party %s: %w", pp.ID, err)
		}
	}
	rows, err := s.queryPK(ctx, "USER#"+p.Sub, "")
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := s.deleteRow(ctx, map[string]types.AttributeValue{"pk": r["pk"], "sk": r["sk"]}); err != nil {
			return fmt.Errorf("store: delete a user row: %w", err)
		}
	}
	return nil
}

// eraseNow hides the party first, so nobody writes to it while its rows go and
// the daily purge finishes it if this stops part-way and nobody runs it again
// (all but an adopted party's member rows, which only name its other players).
func (s *Store) eraseNow(ctx context.Context, pp PersonParty, sub string, games []string, now time.Time) error {
	m, err := s.GetMetaIncludingDeleted(ctx, pp.ID)
	if errors.Is(err, ErrNotFound) { // legacy, or the purge got here first
		_, err := s.erase(ctx, PurgeDue{PartyID: pp.ID}, model.PartyMeta{})
		return err
	}
	if err != nil {
		return err
	}
	check := func(m model.PartyMeta) error {
		if !goesWith(m, sub, games) { // linked to a game since p was read
			return ErrConflict
		}
		return nil
	}
	if err := check(m); err != nil {
		return err
	}
	if m.DeletedAt == nil {
		if m, err = s.SetDeleted(ctx, pp.ID, &now, check); err != nil {
			return err
		}
	}
	for _, u := range pp.members {
		if err := s.deleteRow(ctx, map[string]types.AttributeValue{
			"pk": &types.AttributeValueMemberS{Value: u}, "sk": &types.AttributeValueMemberS{Value: partyPK(pp.ID)},
		}); err != nil {
			return err
		}
	}
	_, sk := keyOf(purgeKey(*m.DeletedAt, pp.ID))
	_, err = s.erase(ctx, PurgeDue{PartyID: pp.ID, sk: sk}, m)
	return err
}

func keyOf(r map[string]types.AttributeValue) (pk, sk string) {
	return r["pk"].(*types.AttributeValueMemberS).Value, r["sk"].(*types.AttributeValueMemberS).Value
}
