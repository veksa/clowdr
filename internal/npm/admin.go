package npm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/veksa/clowdr/internal/config"
	"github.com/veksa/clowdr/internal/store"
	"github.com/veksa/clowdr/pluginsdk"
)

// The registry's admin routes: npm token management and the audit log, served by the npm
// plugin as its admin routes (/v1/x/npm/…, an admin token). An npm token cannot reach them; it
// rotates itself at /npm/-/clowdr/token/rotate.

// TokenRequest creates an npm token.
type TokenRequest struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
	// ExpiresIn is a duration such as "90d" or "720h"; empty means one year.
	ExpiresIn string `json:"expires_in,omitempty"`
}

// AdminHandler serves tokens and audit, under the plugin's admin prefix.
func (h *Handler) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	actor := func(r *http.Request) Actor {
		return Actor{By: pluginsdk.Principal(r), Addr: pluginsdk.ClientIP(r)}
	}
	mux.HandleFunc("GET /tokens", func(w http.ResponseWriter, r *http.Request) {
		ts, err := h.Tokens()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, ts)
	})
	mux.HandleFunc("POST /tokens", func(w http.ResponseWriter, r *http.Request) {
		var req TokenRequest
		if !decodeBody(w, r, &req) {
			return
		}
		var ttl time.Duration
		if req.ExpiresIn != "" {
			d, err := config.ParseDuration(req.ExpiresIn)
			if err != nil || d <= 0 {
				writeErr(w, 400, "expires_in: want a duration such as 90d")
				return
			}
			ttl = d
		}
		secret, t, err := h.CreateToken(req.Name, req.Scopes, ttl, actor(r))
		switch {
		case errors.Is(err, ErrTokenExists):
			writeErr(w, 409, "an npm token named "+req.Name+" exists: rotate or revoke it")
		case err != nil:
			writeErr(w, 400, err.Error())
		default:
			writeJSON(w, 200, TokenResponse{Token: secret, Info: t})
		}
	})
	mux.HandleFunc("DELETE /tokens/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := h.RevokeToken(r.PathValue("name"), actor(r)); err != nil {
			writeErr(w, status(err), "npm token "+r.PathValue("name")+": "+err.Error())
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /tokens/{name}/rotate", func(w http.ResponseWriter, r *http.Request) {
		var req RotateRequest
		if !decodeBody(w, r, &req) {
			return
		}
		secret, t, err := h.RotateToken(r.PathValue("name"), req.Now, actor(r))
		if err != nil {
			writeErr(w, status(err), "npm token "+r.PathValue("name")+": "+err.Error())
			return
		}
		writeJSON(w, 200, TokenResponse{Token: secret, Info: t})
	})
	mux.HandleFunc("GET /audit", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f := AuditFilter{Package: q.Get("package"), Token: q.Get("token"), Action: q.Get("action")}
		if l := q.Get("limit"); l != "" {
			n, err := strconv.Atoi(l)
			if err != nil || n <= 0 {
				writeErr(w, 400, "bad limit")
				return
			}
			f.Limit = n
		}
		if d := q.Get("since"); d != "" {
			dur, err := config.ParseDuration(d)
			if err != nil {
				writeErr(w, 400, "bad since")
				return
			}
			f.Since = time.Now().Add(-dur)
		}
		es, err := h.Audit(f)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, es)
	})
	return mux
}

func status(err error) int {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusBadRequest
}

// decodeBody reads a small JSON body into v; an empty one leaves v as it is.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "bad request: "+err.Error())
		return false
	}
	return true
}
