// Package api builds the HTTP surface shared by the Lambda and local
// entrypoints. Routes live under /api/party/* (the path CloudFront routes to this
// service). Health is public; everything else requires a verified bearer token.
package api

import (
	_ "embed"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// Config injects the service's dependencies into the router.
type Config struct {
	Auth     *auth.Verifier
	Env      string
	Store    *store.Store
	LetsRoll *letsroll.Client // creates games; also answers Games when that is nil
	Games    GameSource       // who is in a game: membership-service (MEMBERSHIP=true)

	// Invited lets someone into the app while it's closed to strangers (04mpl.8).
	Invited Inviter

	// ServiceReleaseRoleARN is the IAM role ARN allowed to POST /releases as a
	// trusted service (encounter-builder-api), authorized by its SigV4 caller
	// identity instead of a GM bearer. Empty disables the service-release path.
	ServiceReleaseRoleARN string

	// PartyCap is how many unlinked stub parties one user may run (ivnf, PARTY_CAP).
	// 0 means DefaultPartyCap.
	PartyCap int
}

// DefaultPartyCap is PartyCap when PARTY_CAP is unset.
const DefaultPartyCap = 50

func (c Config) partyCap() int {
	if c.PartyCap > 0 {
		return c.PartyCap
	}
	return DefaultPartyCap
}

// NewRouter wires the routes. The same *chi.Mux is served by cmd/lambda (via the
// API-Gateway-v2 proxy adapter) and cmd/local (via net/http).
func NewRouter(cfg Config) *chi.Mux {
	if cfg.Auth == nil {
		panic("api: NewRouter requires a non-nil Auth verifier")
	}
	if cfg.Store == nil || cfg.LetsRoll == nil || cfg.Invited == nil {
		panic("api: NewRouter requires a non-nil Store, LetsRoll client and Inviter")
	}
	h := &handler{cfg: cfg}

	r := chi.NewRouter()
	r.Use(requestLogger)

	// Public: liveness/readiness, no auth.
	r.Get("/api/party/healthz", h.health)
	// The API's own contract (public-api.md), public like any API doc.
	r.Get("/api/party/openapi.yaml", serveOpenAPI)

	// Releasing loot is authorized by EITHER the trusted encounter-builder-api
	// service role (SigV4 caller identity, no OIDC bearer) OR a GM bearer. It must
	// sit OUTSIDE the blanket bearer group below — a service call carries no bearer,
	// so cfg.Auth.Middleware would 401 it before its identity is ever checked.
	// requireReleaseAuth does the bearer verification itself on the GM fall-through.
	h.routes(r, cfg.Auth.Middleware)
	// Let's Roll's server only (admin-app.md §3.3), with a service token for us.
	r.With(cfg.Auth.ServiceMiddleware(appName+"-"+cfg.Env+"-svc", "pt:game-use")).
		Get("/api/party/games/{gameID}/in-use", h.gameInUse)
	return r
}

// routes is every party route; bearer guards all but releases. Tests mount it
// with a bearer stand-in, so they exercise the real table.
func (h *handler) routes(r chi.Router, bearer func(http.Handler) http.Handler) {
	r.With(h.requireReleaseAuth, h.followAdoption).Post("/api/party/parties/{gameID}/releases", h.createRelease)
	// Server-to-server (SigV4, the release role only): does sub GM this party?
	r.With(h.followAdoption).Get("/api/party/parties/{gameID}/gm", h.serviceGM)

	// Everything below requires a valid lets-roll OIDC bearer token.
	r.Group(func(r chi.Router) {
		r.Use(bearer)
		// Open to someone the app is closed to: the ways in.
		r.Post("/api/party/access", h.postAccess)
		// Invite links: the token rides in the body so it never reaches a log.
		r.Post("/api/party/invites/lookup", h.lookupInvite)
		r.Post("/api/party/invites/claim", h.claimInvite)
	})

	r.Group(func(r chi.Router) {
		r.Use(bearer, requireOpen)
		r.Get("/api/party/me", h.me)

		// Stub parties (no Let's Roll game): anyone signed in may start one.
		r.Post("/api/party/parties", h.createParty)
		r.Get("/api/party/parties", h.listParties)
		// The caller's Let's Roll games (6gju.15).
		r.Get("/api/party/games", h.listGames)

		// {gameID} is the party id: a lets-roll game id (legacy/linked) or a stub's.
		r.Route("/api/party/parties/{gameID}", func(r chi.Router) {
			// An adopted game id resolves to its party; writes wait out a relink.
			r.Use(h.followAdoption)
			r.With(h.requireMember).Get("/", h.getParty)
			// Delete hides a stub for store.PurgeAfter; restore undoes it (5c66).
			// Not behind requireGM: a hidden party is a 404 to resolveParty.
			r.Delete("/", h.deleteParty)
			r.Post("/restore", h.restoreParty)
			// The local roster: a stub's, or an adopted party's leftover rows.
			r.With(h.requireMember).Get("/characters", h.listCharacters)
			// The Let's Roll roster of a linked or legacy party.
			r.With(h.requireMember).Get("/members", h.listMembers)
			r.With(h.requireGM).Post("/characters", h.createCharacter)
			r.With(h.requireGM).Patch("/characters/{charID}", h.renameCharacter)
			r.With(h.requireMember).Post("/characters/{charID}/unclaim", h.unclaimCharacter)
			r.With(h.requireGM).Put("/invite", h.putInvite)
			r.With(h.requireGM).Get("/invite", h.getInvite)
			r.With(h.requireGM).Delete("/invite", h.deleteInvite)
			// Adoption into a lets-roll game (32oq.3): propose a mapping, then link.
			r.With(h.requireGM).Get("/adoption", h.getAdoption)
			r.With(h.requireGM).Post("/adopt", h.adopt)
			r.With(h.requireGM).Post("/lets-roll-game", h.createGame)

			// Item lifecycle mutations (assign/for_sale/status/identify) are GM-only.
			r.With(h.requireGM).Patch("/items/{itemID}", h.updateItem)
			// Selling credits coins, so it is GM-only like the other money moves.
			r.With(h.requireGM).Post("/items/{itemID}/sell", h.sellItem)
			// Currency moves (assign/split/adjust) into the ledger are GM-only.
			r.With(h.requireGM).Post("/ledger", h.createLedgerEntry)
			// Viewing the party's treasure is open to any campaign member; a
			// non-GM sees masked-unidentified items with their identity hidden.
			r.With(h.requireMember).Get("/treasure", h.getTreasure)
			// Party settings: any member reads them (they shape what players see);
			// only the GM changes them.
			r.With(h.requireMember).Get("/settings", h.getSettings)
			r.With(h.requireGM).Patch("/settings", h.updateSettings)

			// Trades are player-initiated (the only non-GM write surface), so they
			// are gated with requireMember, NOT requireGM.
			r.With(h.requireMember).Post("/trades", h.createTrade)
			r.With(h.requireMember).Get("/trades", h.listTrades)
			r.With(h.requireMember).Post("/trades/{tradeID}/accept", h.acceptTrade)
			r.With(h.requireMember).Post("/trades/{tradeID}/decline", h.declineTrade)
			r.With(h.requireMember).Post("/trades/{tradeID}/cancel", h.cancelTrade)
		})
	})
}

// requestLogger logs one line per request with method, path, status, and duration.
func requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		slog.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.status,
			"bytes", sw.bytes,
			"dur_ms", time.Since(start).Milliseconds(),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

// openAPISpec is the API contract, also at the repo root as a symlink.
// TestOpenAPICoversEveryRoute fails when a route is missing from it.
//
//go:embed openapi.yaml
var openAPISpec []byte

func serveOpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(openAPISpec)
}
