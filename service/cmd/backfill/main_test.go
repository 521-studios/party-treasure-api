package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func one(id string) answer { return answer{EntryID: id} }

func several(cs ...candidate) answer { return answer{Candidates: cs} }

func refOf(t *testing.T, s string) model.ContentRef {
	t.Helper()
	var r model.ContentRef
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFillRef(t *testing.T) {
	answers := map[string]answer{
		"sword": one("E-sword"), "rune": one("E-rune"), "other": one("E-other"),
		"both":  several(candidate{"E-eq", "equipment", "Cane"}, candidate{"E-wp", "weapons", "Cane"}),
		"spell": several(candidate{"E-sp", "spells", "X"}, candidate{"E-it", "equipment", "X"}),
		"feat":  several(candidate{"E-ft", "feats", "Y"}, candidate{"E-s2", "spells", "Y"}),
		"twins": several(candidate{"E-w1", "weapons", "Z"}, candidate{"E-w2", "weapons", "Z"}),
		"gone":  {Gone: true},
		"mixed": several(candidate{"E-w3", "weapons", "M"}, candidate{"E-sh", "shields", "M"}),
		"trio":  several(candidate{"E-e5", "equipment", "R"}, candidate{"E-w5", "weapons", "R"}, candidate{"E-a5", "armor", "R"}),
		"swap":  several(candidate{"E-w4", "weapons", "S"}, candidate{"E-e4", "equipment", "S"}),
		"plate": several(candidate{"E-ar", "armor", "P"}, candidate{"E-s5", "spells", "P"}),
		"tower": several(candidate{"E-s6", "spells", "T"}, candidate{"E-s7", "shields", "T"}),
	}
	for name, tc := range map[string]struct {
		in, want    string
		had, filled int
		left        string // path:reason of each id left alone
	}{
		"pristine":         {`{"game_id":"sword","version":"1.4"}`, `{"entry_id":"E-sword","game_id":"sword","version":"1.4"}`, 0, 1, ""},
		"already done":     {`{"entry_id":"kept","game_id":"sword"}`, `{"entry_id":"kept","game_id":"sword"}`, 1, 0, ""},
		"equipment+weapon": {`{"game_id":"both"}`, `{"entry_id":"E-wp","game_id":"both"}`, 0, 1, ""},
		"item, not spell":  {`{"game_id":"spell"}`, `{"entry_id":"E-it","game_id":"spell"}`, 0, 1, ""},
		"no item fits":     {`{"game_id":"feat"}`, `{"game_id":"feat"}`, 0, 0, "ref.game_id:ambiguous"},
		"two weapons":      {`{"game_id":"twins"}`, `{"game_id":"twins"}`, 0, 0, "ref.game_id:ambiguous"},
		"weapon first":     {`{"game_id":"swap"}`, `{"entry_id":"E-w4","game_id":"swap"}`, 0, 1, ""},
		"weapon+shield":    {`{"game_id":"mixed"}`, `{"game_id":"mixed"}`, 0, 0, "ref.game_id:ambiguous"},
		"three items":      {`{"game_id":"trio"}`, `{"game_id":"trio"}`, 0, 0, "ref.game_id:ambiguous"},
		"armor":            {`{"game_id":"plate"}`, `{"entry_id":"E-ar","game_id":"plate"}`, 0, 1, ""},
		"shield":           {`{"game_id":"tower"}`, `{"entry_id":"E-s7","game_id":"tower"}`, 0, 1, ""},
		"gone":             {`{"game_id":"gone"}`, `{"game_id":"gone"}`, 0, 0, "ref.game_id:the entry is gone"},
		"unknown":          {`{"game_id":"nope"}`, `{"game_id":"nope"}`, 0, 0, "ref.game_id:no match"},
		"custom":           {`{"json":{"game_id":"sword"}}`, `{"json":{"game_id":"sword"}}`, 0, 0, ""},
		"derived: base and both modification forms, not the snapshot": {
			`{"base":{"game_id":"sword"},"modifications":[{"effect_game_id":"rune","grade":2,"n":12345678901234567890},{"kind":"item_effect","params":{"game_id":"both"}}],"json":{"game_id":"sword"}}`,
			`{"base":{"entry_id":"E-sword","game_id":"sword"},"modifications":[{"effect_entry_id":"E-rune","effect_game_id":"rune","grade":2,"n":12345678901234567890},{"kind":"item_effect","params":{"entry_id":"E-wp","game_id":"both"}}],"json":{"game_id":"sword"}}`,
			0, 3, ""},
		"an effect can be a scroll's spell; spell or item is not guessed": {
			`{"base":{"entry_id":"b"},"modifications":[{"effect_game_id":"feat"},{"effect_game_id":"both"},{"effect_game_id":"spell"}]}`,
			`{"base":{"entry_id":"b"},"modifications":[{"effect_entry_id":"E-s2","effect_game_id":"feat"},{"effect_entry_id":"E-wp","effect_game_id":"both"},{"effect_game_id":"spell"}]}`,
			1, 2, "ref.modifications[2].effect_game_id:ambiguous"},
		"an effect that several items fit is not guessed": {
			`{"modifications":[{"effect_game_id":"mixed"},{"effect_game_id":"trio"}]}`, `{"modifications":[{"effect_game_id":"mixed"},{"effect_game_id":"trio"}]}`,
			0, 0, "ref.modifications[0].effect_game_id:ambiguous,ref.modifications[1].effect_game_id:ambiguous"},
		"only an effect's own id is taken as an item or spell": {
			`{"modifications":[{"kind":"item_effect","params":{"replacement_game_id":"feat"}},{"kind":"note","params":{"game_id":"feat"}}]}`,
			`{"modifications":[{"kind":"item_effect","params":{"replacement_game_id":"feat"}},{"kind":"note","params":{"game_id":"feat"}}]}`,
			0, 0, "ref.modifications[0].params.replacement_game_id:ambiguous,ref.modifications[1].params.game_id:ambiguous"},
		"listed in key order": {
			`{"modifications":[{"a_game_id":"nope","b_game_id":"nope","c_game_id":"nope","d_game_id":"nope","e_game_id":"nope"}]}`,
			`{"modifications":[{"a_game_id":"nope","b_game_id":"nope","c_game_id":"nope","d_game_id":"nope","e_game_id":"nope"}]}`,
			0, 0, "ref.modifications[0].a_game_id:no match,ref.modifications[0].b_game_id:no match,ref.modifications[0].c_game_id:no match,ref.modifications[0].d_game_id:no match,ref.modifications[0].e_game_id:no match"},
		"not ids": {`{"modifications":[{"endgame_id":"sword","game_id":""}]}`, `{"modifications":[{"endgame_id":"sword","game_id":""}]}`, 0, 0, ""},
		"a modification that doesn't say its type is only filled by a sole match": {
			`{"base":{"entry_id":"b","game_id":"sword"},"modifications":[{"replacement_game_id":"other"},{"kind":"note","params":[{"game_id":"spell"}]},{"effect_entry_id":"k","effect_game_id":"rune","json":{"game_id":"sword"}}]}`,
			`{"base":{"entry_id":"b","game_id":"sword"},"modifications":[{"replacement_entry_id":"E-other","replacement_game_id":"other"},{"kind":"note","params":[{"game_id":"spell"}]},{"effect_entry_id":"k","effect_game_id":"rune","json":{"game_id":"sword"}}]}`,
			2, 1, "ref.modifications[1].params[0].game_id:ambiguous"},
	} {
		t.Run(name, func(t *testing.T) {
			in := refOf(t, tc.in)
			got, res, err := fillRef(in, answers)
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := json.Marshal(got); string(b) != tc.want {
				t.Errorf("got  %s\nwant %s", b, tc.want)
			}
			if b, _ := json.Marshal(in); string(b) != tc.in {
				t.Errorf("input changed to %s", b)
			}
			var left []string
			for _, u := range res.unresolved {
				left = append(left, u.path+":"+u.reason)
			}
			if res.had != tc.had || res.filled != tc.filled || strings.Join(left, ",") != tc.left {
				t.Errorf("had %d filled %d left %v", res.had, res.filled, left)
			}
			if _, again, _ := fillRef(got, answers); again.filled != 0 {
				t.Errorf("a second run filled %d more", again.filled)
			}
		})
	}
}

func TestFillRefModifications(t *testing.T) {
	raw := `{ "z": 1, "a": 2 }`
	got, _, err := fillRef(model.ContentRef{Modifications: []json.RawMessage{json.RawMessage(raw)}}, nil)
	if err != nil || string(got.Modifications[0]) != raw {
		t.Errorf("nothing to fill, but it became %s, err %v", got.Modifications[0], err)
	}
	bad := model.ContentRef{Base: &model.ContentRef{Modifications: []json.RawMessage{json.RawMessage(`{`)}}}
	if _, _, err := fillRef(bad, nil); err == nil || !strings.Contains(err.Error(), "ref.base.modifications[0]") {
		t.Errorf("an unreadable modification: err = %v", err)
	}
}

type fakeStore struct {
	items map[string]model.Item
	errs  map[string]error
	calls int
}

func (f *fakeStore) UpdateItem(_ context.Context, _, id string, apply func(model.Item) (model.Item, error)) (model.Item, error) {
	f.calls++
	it, err := apply(f.items[id])
	if f.errs[id] != nil { // like the real store, a save fails after apply has run
		return model.Item{}, f.errs[id]
	}
	if err == nil {
		f.items[id] = it
	}
	return it, err
}

func TestRun(t *testing.T) {
	pristine := model.Item{Name: "Longsword", Ref: model.ContentRef{GameID: "sword"}}
	// As stored now, changed since the scan: a new owner, and the ref wrapped by a rune.
	edited := model.Item{Name: "Longsword", Owner: "CHARACTER#1", Ref: model.ContentRef{
		Base:          &model.ContentRef{GameID: "sword"},
		Modifications: []json.RawMessage{json.RawMessage(`{"effect_game_id":"sword"}`)},
	}}
	setup := func() ([]row, *fakeStore) {
		rows := []row{
			{partyID: "P", itemID: "a", item: pristine},
			{partyID: "P", itemID: "b", item: model.Item{Name: "Odd", Ref: model.ContentRef{GameID: "feat"}}},
			{partyID: "P", itemID: "c", item: model.Item{Name: "Done", Ref: model.ContentRef{EntryID: "E", GameID: "sword"}}},
			{partyID: "P", itemID: "d", item: model.Item{Name: "Old", Ref: model.ContentRef{GameID: "gone"}}},
			{partyID: "P", itemID: "e", item: model.Item{Name: "Odd 2", Ref: model.ContentRef{GameID: "feat"}}},
		}
		items := map[string]model.Item{"a": edited}
		for _, r := range rows[1:] {
			items[r.itemID] = r.item
		}
		return rows, &fakeStore{errs: map[string]error{}, items: items}
	}
	resolve := func(_ context.Context, ids []string) (map[string]answer, error) {
		if strings.Join(ids, ",") != "sword,feat,gone" {
			t.Errorf("resolved %v", ids)
		}
		return map[string]answer{"sword": one("E"), "gone": {Gone: true}, "feat": several(candidate{"E1", "feats", "Y"}, candidate{"E2", "spells", "Y"})}, nil
	}
	ctx := context.Background()

	t.Run("a dry run only reports", func(t *testing.T) {
		rows, st := setup()
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, false); err != nil {
			t.Fatal(err)
		}
		if st.calls != 0 {
			t.Errorf("%d saves", st.calls)
		}
		for _, want := range []string{
			`LEFT party P item b "Odd" ref.game_id feat: ambiguous; feats "Y" E1; spells "Y" E2`,
			"5 items, 3 distinct", "1 already done, 1 resolve to one entry, 0 written", "2 ambiguous, 1 gone, 0 no match",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("missing %q in\n%s", want, out.String())
			}
		}
	})
	t.Run("a write fills the row as it is now", func(t *testing.T) {
		rows, st := setup()
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, true); err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(st.items["a"].Ref)
		if want := `{"base":{"entry_id":"E","game_id":"sword"},"modifications":[{"effect_entry_id":"E","effect_game_id":"sword"}]}`; string(a) != want {
			t.Errorf("item a's ref = %s", a)
		}
		if st.items["a"].Owner != "CHARACTER#1" {
			t.Error("the new owner was overwritten")
		}
		if st.calls != 1 || st.items["b"].Ref.EntryID != "" {
			t.Errorf("%d saves, item b = %+v", st.calls, st.items["b"])
		}
		if !strings.Contains(out.String(), "1 resolve to one entry, 2 written") {
			t.Error(out.String())
		}
	})
	for name, tc := range map[string]struct {
		err     error
		says    string
		wantErr bool
	}{
		"edited while saving": {store.ErrConflict, "CHANGED party P item a: edited while saving; run again", true},
		"changed count":       {store.ErrConflict, "1 changed while saving, 0 deleted since the scan, 0 failed", true},
		"failed count":        {errors.New("throttled"), "0 changed while saving, 0 deleted since the scan, 1 failed", true},
		"deleted since":       {store.ErrNotFound, "1 deleted since the scan", false},
		"save failed":         {errors.New("throttled"), "FAILED party P item a: throttled", true},
	} {
		t.Run(name, func(t *testing.T) {
			rows, st := setup()
			st.errs["a"] = tc.err
			var out bytes.Buffer
			if err := run(ctx, &out, rows, resolve, st, true); (err != nil) != tc.wantErr {
				t.Errorf("err = %v", err)
			}
			if !strings.Contains(out.String(), tc.says) || !strings.Contains(out.String(), "0 written") {
				t.Error(out.String())
			}
		})
	}
	t.Run("an unreadable row fails the run but not the others", func(t *testing.T) {
		rows, st := setup()
		rows = append([]row{{partyID: "P", itemID: "x", err: errors.New("bad")}}, rows...)
		var out bytes.Buffer
		if err := run(ctx, &out, rows, resolve, st, true); err == nil {
			t.Error("no error")
		}
		if st.items["a"].Ref.Base.EntryID != "E" || !strings.Contains(out.String(), "FAILED party P item x: bad") {
			t.Error(out.String())
		}
	})
	t.Run("nothing is saved when resolve fails", func(t *testing.T) {
		rows, st := setup()
		fail := func(context.Context, []string) (map[string]answer, error) { return nil, errors.New("503") }
		if err := run(ctx, io.Discard, rows, fail, st, true); err == nil || st.calls != 0 {
			t.Errorf("err %v, %d saves", err, st.calls)
		}
	})
}

func TestResolve(t *testing.T) {
	var sizes []int
	reply := func(refs []answer) (int, []answer) { return 200, refs }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if sum := sha256.Sum256(body); r.Header.Get("x-amz-content-sha256") != hex.EncodeToString(sum[:]) {
			t.Error("wrong body hash")
		}
		var in struct{ Refs []answer }
		if err := json.Unmarshal(body, &in); err != nil {
			t.Error(err)
		}
		sizes = append(sizes, len(in.Refs))
		status, out := reply(in.Refs)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	res := &resolver{url: srv.URL, http: srv.Client()}
	ids := make([]string, maxResolveRefs+1)
	for i := range ids {
		ids[i] = fmt.Sprint("g", i)
	}
	got, err := res.resolve(context.Background(), ids)
	if err != nil || len(got) != len(ids) || fmt.Sprint(sizes) != "[500 1]" {
		t.Errorf("%d answers in calls of %v, err %v", len(got), sizes, err)
	}
	for name, bad := range map[string]func([]answer) (int, []answer){
		"status":    func(a []answer) (int, []answer) { return 503, a },
		"too few":   func(a []answer) (int, []answer) { return 200, a[:1] },
		"reordered": func(a []answer) (int, []answer) { a[0], a[1] = a[1], a[0]; return 200, a },
	} {
		reply = bad
		if _, err := res.resolve(context.Background(), ids[:2]); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

type fakeScan struct {
	pages [][]map[string]types.AttributeValue
	in    *dynamodb.ScanInput
	err   error // on the second page
}

func (f *fakeScan) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	f.in = in
	n := 0
	if in.ExclusiveStartKey != nil {
		if f.err != nil {
			return nil, f.err
		}
		n = 1
	}
	out := &dynamodb.ScanOutput{Items: f.pages[n]}
	if n+1 < len(f.pages) {
		out.LastEvaluatedKey = map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "x"}}
	}
	return out, nil
}

func TestScanItems(t *testing.T) {
	av := func(id, payload string) map[string]types.AttributeValue {
		return map[string]types.AttributeValue{
			"pk":      &types.AttributeValueMemberS{Value: "PARTY#P"},
			"sk":      &types.AttributeValueMemberS{Value: "ITEM#" + id},
			"payload": &types.AttributeValueMemberS{Value: payload},
		}
	}
	db := &fakeScan{pages: [][]map[string]types.AttributeValue{
		{av("a", `{"name":"Sword","ref":{"game_id":"g"}}`)}, {av("b", `{`)},
	}}
	rows, err := scanItems(context.Background(), db, "t")
	if err != nil || len(rows) != 2 {
		t.Fatalf("%d rows, err %v", len(rows), err)
	}
	if r := rows[0]; r.partyID != "P" || r.itemID != "a" || r.item.Ref.GameID != "g" || r.err != nil {
		t.Errorf("row 0 = %+v", r)
	}
	if rows[1].itemID != "b" || rows[1].err == nil {
		t.Errorf("row 1 = %+v", rows[1])
	}
	if got := fmt.Sprintf("%s|%s|%s|%s", *db.in.TableName, *db.in.FilterExpression,
		str(db.in.ExpressionAttributeValues[":pk"]), str(db.in.ExpressionAttributeValues[":sk"])); got != "t|begins_with(pk, :pk) AND begins_with(sk, :sk)|PARTY#|ITEM#" {
		t.Errorf("scanned %s", got)
	}
	db.err = errors.New("throttled")
	if _, err := scanItems(context.Background(), db, "t"); !errors.Is(err, db.err) {
		t.Errorf("a failed page: err = %v", err)
	}
}

func TestParseArgs(t *testing.T) {
	if env, write, err := parseArgs([]string{"-env", "staging"}); env != "staging" || write || err != nil {
		t.Errorf("default: %s %v %v", env, write, err)
	}
	if env, write, err := parseArgs([]string{"-env", "production", "-write"}); env != "production" || !write || err != nil {
		t.Errorf("write: %s %v %v", env, write, err)
	}
	for _, args := range [][]string{nil, {"-env", "prod"}, {"-env", "staging", "-wirte"}} {
		if _, _, err := parseArgs(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	for env, host := range map[string]string{"staging": "party-treasure.staging.521studios.com", "production": "party-treasure.521studios.com"} {
		if got := resolveURLs[env]; got != "https://"+host+"/api/pfsrd2/resolve" {
			t.Errorf("%s resolves at %s", env, got)
		}
	}
}
