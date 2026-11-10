package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/521studios/party-treasure-api/internal/auth"
)

type handler struct {
	cfg Config
}

// gmCtxKey carries whether the authorized caller is the GM of the campaign, set
// by requireMember/requireGM so handlers can mask content for non-GM viewers.
type gmCtxKey struct{}

func withGM(ctx context.Context, isGM bool) context.Context {
	return context.WithValue(ctx, gmCtxKey{}, isGM)
}

func isGM(ctx context.Context) bool {
	v, _ := ctx.Value(gmCtxKey{}).(bool)
	return v
}

func (h *handler) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "env": h.cfg.Env})
}

// me echoes the verified identity from the bearer token — the end-to-end proof of
// the auth seam (reachable only through the auth middleware).
func (h *handler) me(w http.ResponseWriter, r *http.Request) {
	tok := auth.Token(r.Context())
	if tok == nil {
		writeJSON(w, http.StatusUnauthorized, errBody("no token"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sub":       tok.Subject(),
		"issuer":    tok.Issuer(),
		"audience":  tok.Audience(),
		"expiresAt": tok.Expiration(),
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errBody(msg string) map[string]string { return map[string]string{"error": msg} }

// internalError logs err, which the client never sees, and writes a 500 with msg.
func internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	slog.ErrorContext(r.Context(), msg, "path", r.URL.Path, "error", err)
	writeJSON(w, http.StatusInternalServerError, errBody(msg))
}
