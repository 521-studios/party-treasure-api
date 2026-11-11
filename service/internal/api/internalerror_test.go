package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// prefixFails fails every read, write and query of rows whose sk starts with
// prefix, once set; everything else goes to the in-memory table.
type prefixFails struct {
	*memDynamo
	prefix string
}

func (d *prefixFails) hit(sk string) bool { return d.prefix != "" && strings.HasPrefix(sk, d.prefix) }

func (d *prefixFails) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.hit(av(in.Key["sk"])) {
		return nil, errBoom
	}
	return d.memDynamo.GetItem(ctx, in, opts...)
}

func (d *prefixFails) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if d.hit(av(in.Item["sk"])) {
		return nil, errBoom
	}
	return d.memDynamo.PutItem(ctx, in, opts...)
}

func (d *prefixFails) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if d.hit(av(in.ExpressionAttributeValues[":sk"])) {
		return nil, errBoom
	}
	return d.memDynamo.Query(ctx, in, opts...)
}

// Every store failure behind a 500 is logged with its cause, so a production 500
// can be diagnosed (54w6.4).
func TestStoreFailures_Are500AndLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	base, _ := newHandler(t, true, 0)
	db := &prefixFails{memDynamo: newMem()}
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(db, "t")
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":5}`)
	offer := `{"from":"POOL","to":"CHARACTER#1","item_ids":["` + itemID + `"],"client_ulid":"T1"}`

	for _, c := range []struct {
		name, prefix, method, path, body, msg string
	}{
		{"treasure items", "ITEM#", http.MethodGet, treasurePath, "", "could not list items"},
		{"treasure ledger", "LEDGER#", http.MethodGet, treasurePath, "", "could not list ledger"},
		{"list trades", "TRADE#", http.MethodGet, tradesPath, "", "could not list trades"},
		{"prior trade", "TRADE#", http.MethodPost, tradesPath, offer, "could not check for a prior trade"},
		{"offered items", "ITEM#", http.MethodPost, tradesPath, offer, "could not load the offered items"},
	} {
		logs.Reset()
		db.prefix = c.prefix
		rec := do(t, router, c.method, c.path, c.body)
		db.prefix = ""
		if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), c.msg) {
			t.Errorf("%s: %d %s, want 500 %q", c.name, rec.Code, rec.Body, c.msg)
		}
		if got := logs.String(); !strings.Contains(got, c.msg) || !strings.Contains(got, errBoom.Error()) {
			t.Errorf("%s: log %q lacks %q and the cause %q", c.name, got, c.msg, errBoom)
		}
	}
}

// The trade write fails only after its reads succeed, so it needs a store whose
// trade reads work: fail the PutItem alone.
type tradePutFails struct{ *memDynamo }

func (d *tradePutFails) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if strings.HasPrefix(av(in.Item["sk"]), "TRADE#") {
		return nil, errBoom
	}
	return d.memDynamo.PutItem(ctx, in, opts...)
}

func TestTradeSaveFailure_Is500AndLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	base, _ := newHandler(t, true, 0)
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(&tradePutFails{newMem()}, "t")
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	rec, _ := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "could not save the trade") ||
		!strings.Contains(logs.String(), errBoom.Error()) {
		t.Fatalf("save failure = %d %s; log %q", rec.Code, rec.Body, logs.String())
	}
}
