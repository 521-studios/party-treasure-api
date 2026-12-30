package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Scan applies Person's filter, three rows a page.
func (m *memDynamo) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	if f := aws.ToString(in.FilterExpression); f != "pk = :user OR sk = :meta OR begins_with(sk, :char) OR begins_with(sk, :party)" {
		return nil, errors.New("this fake doesn't know the filter " + f)
	}
	v := in.ExpressionAttributeValues
	keys := slices.Sorted(maps.Keys(m.items))
	if in.ExclusiveStartKey != nil {
		i, _ := slices.BinarySearch(keys, ck(in.ExclusiveStartKey))
		keys = keys[i+1:]
	}
	out := &dynamodb.ScanOutput{}
	for i, k := range keys {
		it := m.items[k]
		if av(it["pk"]) == av(v[":user"]) || av(it["sk"]) == av(v[":meta"]) || strings.HasPrefix(av(it["sk"]), av(v[":char"])) || strings.HasPrefix(av(it["sk"]), av(v[":party"])) {
			out.Items = append(out.Items, it)
		}
		if i == 2 && len(keys) > 3 {
			out.LastEvaluatedKey = map[string]types.AttributeValue{"pk": it["pk"], "sk": it["sk"]}
			break
		}
	}
	return out, nil
}

// failAfter fails every write after the first n.
type failAfter struct {
	*memDynamo
	n int
}

func (f *failAfter) spend() error {
	if f.n--; f.n < 0 {
		return errors.New("throttled")
	}
	return nil
}

func (f *failAfter) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := f.spend(); err != nil {
		return nil, err
	}
	return f.memDynamo.PutItem(ctx, in, o...)
}

func (f *failAfter) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if err := f.spend(); err != nil {
		return nil, err
	}
	return f.memDynamo.DeleteItem(ctx, in, o...)
}

func (f *failAfter) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if err := f.spend(); err != nil {
		return nil, err
	}
	return f.memDynamo.TransactWriteItems(ctx, in, o...)
}

type forgetIDs struct{ own, deleted, theirs, gone, handed, taken string }

// twoPeople is a table where "ann-sub" is to be forgotten and "bob-sub" isn't.
// Let's Roll deleted games 71 (adopted) and 72 (legacy); Ann adopted game 73,
// but someone else runs it now; Bob adopted game 76, which Ann runs now and
// Let's Roll deleted; 74 is a legacy party she has nothing to do with.
func twoPeople(t *testing.T) (*memDynamo, forgetIDs) {
	t.Helper()
	mem := newMem()
	st := store.New(mem, "t")
	r := stubRouter(t, mem)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mk := func(name string) string {
		id := decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"`+name+`","client_ulid":"C`+name+`"}`)).ID
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/releases",
			`{"client_ulid":"R1","coins":{"gp":9},"items":[{"ref":{"game_id":"g"},"name":"Sword","qty":1}]}`), http.StatusCreated, "release")
		return id
	}
	play := func(party, char, sub string) {
		_, _, err := st.AddOwnCharacter(ctx, party, model.Character{ID: char, Name: char, OwnerSub: sub})
		must(err)
	}
	adopt := func(party, game string) {
		old, err := st.GetMeta(ctx, party)
		must(err)
		linked := old
		linked.LetsRollGameID = game
		chars, err := st.ListCharacters(ctx, party)
		must(err)
		bare := slices.Clone(chars) // as the API's adoption does: the subs go, the USER# rows stay
		for i := range bare {
			bare[i].OwnerSub = ""
		}
		must(st.Adopt(ctx, store.Adoption{Old: old, Meta: linked, OldCharacters: chars, Characters: bare}))
	}
	var ids forgetIDs
	asUser(t, "ann-sub", nil, func(t *testing.T) {
		ids.own, ids.deleted, ids.gone, ids.handed = mk("Own"), mk("Deleted"), mk("Gone"), mk("Handed")
		want(t, do(t, r, http.MethodPut, "/api/party/parties/"+ids.own+"/invite", `{}`), http.StatusCreated, "invite")
	})
	asUser(t, "bob-sub", nil, func(t *testing.T) { ids.theirs, ids.taken = mk("Theirs"), mk("Taken") })
	play(ids.taken, "CatInTaken", "cat-sub")
	play(ids.own, "BobInOwn", "bob-sub")
	play(ids.own, "AnnInOwn", "ann-sub")
	play(ids.theirs, "AnnInTheirs", "ann-sub")
	play(ids.theirs, "BobInTheirs", "bob-sub")
	play(ids.handed, "AnnInHanded", "ann-sub")
	asUser(t, "ann-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+ids.deleted, ""), http.StatusNoContent, "delete")
	})
	adopt(ids.gone, "71")
	adopt(ids.handed, "73")
	adopt(ids.taken, "76")
	for _, g := range []string{"72", "74"} {
		must(st.PutLedger(ctx, g, model.LedgerEntry{ID: "L" + g, Kind: "release"}))
	}
	return mem, ids
}

func blob(it map[string]types.AttributeValue) string {
	s := av(it["pk"]) + " " + av(it["sk"])
	if p, ok := it["payload"]; ok {
		s += " " + av(p)
	}
	return s
}

func TestForget_ErasesOnePersonAndNobodyElse(t *testing.T) {
	ctx, games := context.Background(), []string{"71", "72", "76"}
	forget := func(db store.DynamoAPI, mem *memDynamo) error {
		p, err := store.New(mem, "t").Person(ctx, mem, "ann-sub", games)
		if err != nil {
			t.Fatal(err)
		}
		return store.New(db, "t").Forget(ctx, p, games, time.Now())
	}
	// Stop it after every possible number of writes; one more run always finishes.
	for n := 0; ; n++ {
		mem, ids := twoPeople(t)
		before := map[string]string{}
		for k, it := range mem.items {
			before[k] = blob(it)
		}
		first := forget(&failAfter{mem, n}, mem)
		if first != nil {
			if err := forget(mem, mem); err != nil {
				t.Fatalf("rerun after %d writes: %v", n, err)
			}
		}

		for _, gone := range []string{"ann-sub", ids.own, ids.deleted, ids.gone, ids.taken, "PARTY#72 ", "GAME#71"} {
			for k, it := range mem.items {
				// A run that stops between META and its PURGE marker leaves the
				// marker, which names nobody, for the daily purge.
				if strings.Contains(blob(it), gone) && !(first != nil && av(it["pk"]) == "PURGE") {
					t.Fatalf("after %d writes and a rerun, %q still in %s", n, gone, k)
				}
			}
		}
		stripped := map[string]bool{"PARTY#" + ids.theirs + "\x00CHAR#AnnInTheirs": true, "PARTY#" + ids.handed + "\x00META": true}
		for k, was := range before {
			erased := strings.HasPrefix(k, "USER#ann-sub") || strings.HasPrefix(k, "PARTY#72\x00") || strings.HasPrefix(k, "GAME#71") || strings.HasPrefix(k, "GAME#76") || strings.HasPrefix(k, "INVITE#") ||
				strings.Contains(k, ids.own) || strings.Contains(k, ids.deleted) || strings.Contains(k, ids.gone) || strings.Contains(k, ids.taken) || strings.Contains(was, ids.taken)
			it, there := mem.items[k]
			switch {
			case erased && there && av(it["pk"]) != "PURGE":
				t.Fatalf("not erased: %s", k)
			case !erased && !there:
				t.Fatalf("erased someone else's row: %s", k)
			case !erased && !stripped[k] && blob(it) != was:
				t.Fatalf("changed someone else's row: %s", k)
			}
		}
		p, err := store.New(mem, "t").Person(ctx, mem, "ann-sub", games)
		if err != nil || len(p.Rows)+len(p.Parties)+len(p.Linked)+len(p.Characters)+p.UserRows != 0 {
			t.Fatalf("a last look must find nothing: %+v, %v", p, err)
		}
		if first == nil {
			if n < 20 {
				t.Fatalf("only %d writes: is the setup still whole?", n)
			}
			return
		}
	}
}

func TestPerson_ListsTheirsWithoutOtherPeoplesIDs(t *testing.T) {
	mem, ids := twoPeople(t)
	p, err := store.New(mem, "t").Person(context.Background(), mem, "ann-sub", []string{"71", "72"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Parties) != 4 || len(p.Characters) != 1 || len(p.Linked) != 1 || p.Linked[0].ID != ids.handed || p.Linked[0].GameID != "73" {
		t.Fatalf("found %+v", p)
	}
	out, err := json.Marshal(p.Rows)
	if err != nil {
		t.Fatal(err)
	}
	for s, in := range map[string]bool{"bob-sub": false, "BobInTheirs": false, "BobInOwn": true, "Sword": true, "AnnInTheirs": true, "PARTY#74": false} {
		if strings.Contains(string(out), s) != in {
			t.Errorf("%q in the list = %v, want %v", s, !in, in)
		}
	}
}

// A party linked to a game between the list and the delete isn't hers to erase.
func TestForget_PartyLinkedSinceTheListIsKept(t *testing.T) {
	mem, ids := twoPeople(t)
	st, ctx := store.New(mem, "t"), context.Background()
	p, err := st.Person(ctx, mem, "ann-sub", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMeta(ctx, ids.own, func(m model.PartyMeta) model.PartyMeta { m.LetsRollGameID = "75"; return m }); err != nil {
		t.Fatal(err)
	}
	if err := st.Forget(ctx, p, nil, time.Now()); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if m, err := st.GetMeta(ctx, ids.own); err != nil || m.LetsRollGameID != "75" {
		t.Fatalf("the linked party: %+v, %v", m, err)
	}
}

// A linked party is hidden only to be erased: its stored GM can't bring it back.
func TestRestore_RefusesALinkedParty(t *testing.T) {
	mem, ids := twoPeople(t)
	st, now := store.New(mem, "t"), time.Now()
	if _, err := st.SetDeleted(context.Background(), ids.taken, &now, func(model.PartyMeta) error { return nil }); err != nil {
		t.Fatal(err)
	}
	asUser(t, "bob-sub", nil, func(t *testing.T) {
		r := stubRouter(t, mem)
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+ids.taken+"/restore", ""), http.StatusNotFound, "restore")
		if b := do(t, r, http.MethodGet, "/api/party/parties?deleted=true", "").Body.String(); strings.Contains(b, ids.taken) {
			t.Fatalf("offered for restore: %s", b)
		}
	})
}
