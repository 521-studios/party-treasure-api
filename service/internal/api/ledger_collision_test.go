package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
)

// 5l2p: releases and currency moves share the LEDGER# SK namespace and a
// release's id IS its client_ulid, so a client_ulid reused across the two kinds
// is a collision. Neither create-path may clobber or silently drop the other.

// A release whose client_ulid hits an existing currency move must 409 — a bare
// create would OVERWRITE that append-only move row and corrupt the balance.
func TestRelease_ClientULIDCollidesWithMove_409(t *testing.T) {
	h, _ := newHandler(t, true, 0) // GM
	router := partyRoutes(h)

	// Seed a currency move at id COLLIDE1.
	if rec := do(t, router, http.MethodPost, ledgerPath,
		`{"kind":"assign","to":"CHARACTER#1","coins":{"gp":5},"client_ulid":"COLLIDE1"}`); rec.Code != http.StatusCreated {
		t.Fatalf("seed move = %d, want 201; body=%s", rec.Code, rec.Body)
	}

	// A release reusing that id must be rejected, not overwrite the move.
	rec := do(t, router, http.MethodPost, relPath,
		`{"client_ulid":"COLLIDE1","coins":{"gp":99},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("colliding release = %d, want 409; body=%s", rec.Code, rec.Body)
	}

	// The move row is intact (still an assign with gp 5, not clobbered to a release).
	got, found, err := h.cfg.Store.GetLedgerEntry(context.Background(), "g1", "COLLIDE1")
	if err != nil || !found {
		t.Fatalf("move lookup = (found=%v, err=%v), want found", found, err)
	}
	if got.Kind != model.LedgerAssign || got.Coins.GP != 5 {
		t.Fatalf("move was clobbered: %+v", got)
	}
}

// A currency move whose client_ulid hits an existing release must 409 — the old
// behaviour replayed the release (200) and silently DROPPED the money move.
func TestLedger_ClientULIDCollidesWithRelease_409(t *testing.T) {
	h, _ := newHandler(t, true, 0) // GM
	router := partyRoutes(h)

	// Seed a release at id COLLIDE2.
	if rec := do(t, router, http.MethodPost, relPath,
		`{"client_ulid":"COLLIDE2","coins":{"gp":10},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`); rec.Code != http.StatusCreated {
		t.Fatalf("seed release = %d, want 201; body=%s", rec.Code, rec.Body)
	}

	// A currency move reusing that id must be rejected, not replay-and-drop.
	rec := do(t, router, http.MethodPost, ledgerPath,
		`{"kind":"assign","to":"CHARACTER#1","coins":{"gp":5},"client_ulid":"COLLIDE2"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("colliding move = %d, want 409 (must not replay the release); body=%s", rec.Code, rec.Body)
	}
}
