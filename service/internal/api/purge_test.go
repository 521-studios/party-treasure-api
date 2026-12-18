package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// rowsMentioning counts rows whose key or payload holds s.
func rowsMentioning(mem *memDynamo, s string) int {
	n := 0
	for _, it := range mem.items {
		blob := av(it["pk"]) + av(it["sk"])
		if p, ok := it["payload"]; ok {
			blob += av(p)
		}
		if strings.Contains(blob, s) {
			n++
		}
	}
	return n
}

// The purge (5c66) erases a deleted party once PurgeAfter has passed, with every
// row that points at it, and nothing else.
func TestPurge_ErasesDueDeletedPartiesOnly(t *testing.T) {
	mem := newMem()
	st := store.New(mem, "t")
	r := stubRouter(t, mem)
	ctx := context.Background()
	gone, tok := stubWithInvite(t, r)
	var kept, restored string
	asUser(t, "player-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusOK, "claim")
	})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		g := "/api/party/parties/" + gone
		want(t, do(t, r, http.MethodPost, g+"/releases", `{"client_ulid":"R1","coins":{"gp":9},"items":[{"ref":{"game_id":"g"},"name":"Sword","qty":1}]}`), http.StatusCreated, "release")
		want(t, do(t, r, http.MethodPost, g+"/ledger", `{"kind":"assign","to":"CHARACTER#P","coins":{"gp":3}}`), http.StatusCreated, "assign")
		kept = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Kept","client_ulid":"K"}`)).ID
		restored = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Back","client_ulid":"B"}`)).ID
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+kept+"/releases", `{"client_ulid":"R2","coins":{"gp":1}}`), http.StatusCreated, "release kept")
		want(t, do(t, r, http.MethodDelete, g, ""), http.StatusNoContent, "delete")
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+restored, ""), http.StatusNoContent, "delete the one to restore")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+restored+"/restore", ""), http.StatusOK, "restore")
	})
	keptRows := rowsMentioning(mem, kept)
	if rowsMentioning(mem, gone) < 8 {
		t.Fatalf("setup: only %d rows for the deleted party", rowsMentioning(mem, gone))
	}

	// Not due yet: nothing is listed.
	if due, err := st.DuePurges(ctx, time.Now().Add(store.PurgeAfter-time.Hour)); err != nil || len(due) != 0 {
		t.Fatalf("due before PurgeAfter = %v, %v", due, err)
	}
	late := time.Now().Add(store.PurgeAfter + time.Minute)
	due, err := st.DuePurges(ctx, late)
	if err != nil || len(due) != 1 || due[0].PartyID != gone {
		t.Fatalf("due = %+v, %v; want just %s", due, err, gone)
	}
	n, err := st.PurgeParty(ctx, due[0], late)
	if err != nil {
		t.Fatal(err)
	}
	if left := rowsMentioning(mem, gone); left != 0 {
		t.Fatalf("%d rows still mention the purged party", left)
	}
	if n["USER"] != 3 || n["INVITE"] != 1 || n["INVITE_HASH"] != 1 || n["META"] != 1 || n["ITEM"] != 1 || n["CHAR"] != 1 {
		t.Fatalf("counts = %v; want USER 3 (GM, player, CREATE#), INVITE 1, INVITE_HASH 1, META 1, ITEM 1, CHAR 1", n)
	}
	if purgeMarkers(mem) != 0 {
		t.Fatal("marker left behind")
	}
	if rowsMentioning(mem, kept) != keptRows {
		t.Fatal("the purge touched a live party")
	}
	if due, _ := st.DuePurges(ctx, late); len(due) != 0 {
		t.Fatalf("due after the purge = %v", due)
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 2 {
			t.Fatalf("GM's parties after the purge = %+v; want Kept and Back", l)
		}
	})

	// A party that isn't due when PurgeParty reads it (the clock moved back, or
	// it was handed a marker early) loses only its marker, never its data.
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+kept, ""), http.StatusNoContent, "delete kept")
	})
	due, _ = st.DuePurges(ctx, late)
	if len(due) != 1 {
		t.Fatalf("due = %v", due)
	}
	before := rowsMentioning(mem, kept)
	if n, err := st.PurgeParty(ctx, due[0], time.Now()); err != nil || len(n) != 0 || rowsMentioning(mem, kept) != before-1 || purgeMarkers(mem) != 0 {
		t.Fatalf("early purge erased %v (err %v); want only its marker", n, err)
	}

	// A run that stopped after deleting META (so after the pointers, which go
	// first): the next one finishes the partition and the marker.
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+kept+"/restore", ""), http.StatusOK, "restore kept")
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+kept, ""), http.StatusNoContent, "delete kept again")
	})
	for k, it := range mem.items {
		if pk := av(it["pk"]); pk != "PURGE" && (pk != "PARTY#"+kept || av(it["sk"]) == "META") && strings.Contains(k+av(it["payload"]), kept) {
			delete(mem.items, k) // the pointers and META, as the first run left it
		}
	}
	due, _ = st.DuePurges(ctx, late)
	if len(due) != 1 {
		t.Fatalf("due = %v", due)
	}
	if _, err := st.PurgeParty(ctx, due[0], late); err != nil || rowsMentioning(mem, "PARTY#"+kept) != 0 || purgeMarkers(mem) != 0 {
		t.Fatalf("resumed purge: err %v, %d partition rows left", err, rowsMentioning(mem, "PARTY#"+kept))
	}

	// A stale marker for a party that's live again loses only the marker.
	if _, err := mem.PutItem(ctx, &dynamodb.PutItemInput{Item: map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "PURGE"}, "sk": &types.AttributeValueMemberS{Value: "2000-01-01T00:00:00Z#" + restored},
	}}); err != nil {
		t.Fatal(err)
	}
	before = rowsMentioning(mem, restored)
	due, _ = st.DuePurges(ctx, late)
	if len(due) != 1 || due[0].PartyID != restored {
		t.Fatalf("due = %v", due)
	}
	if n, err := st.PurgeParty(ctx, due[0], late); err != nil || len(n) != 0 || rowsMentioning(mem, restored) != before-1 || purgeMarkers(mem) != 0 {
		t.Fatalf("stale marker erased %v (err %v); want only the marker", n, err)
	}
}
