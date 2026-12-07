package admin

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// verifyTokenPrefix is where an HTTP-01 hostname check fetches a
// challenge's token: http://<hostname>/.well-known/txco-verify/<token>.
const verifyTokenPrefix = "/.well-known/txco-verify/"

// handleVerifyToken answers that fetch on the node that issued the
// challenge. The web personality answers it too, from its own copy of
// the challenges; a fleet whose web nodes hold none (challenges aren't
// synced) has its proxy pass the path here instead, from every
// hostname's :80, with --verify-http-port 80.
//
// No auth, like tls-ask: the asker names the token, and the answer only
// echoes it when it is a live http-01 challenge's. Anything else is a
// plain 404, checked for shape before any lookup.
func (c *Controller) handleVerifyToken(w http.ResponseWriter, r *http.Request) {
	token := mux.Vars(r)["token"]
	if !challengeTokenShape(token) || c.tenants == nil {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	ch, err := c.tenants.LookupChallengeByToken(ctx, token)
	if err != nil || ch == nil || ch.Method != "http-01" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, ch.Token)
}

// challengeTokenShape reports whether s looks like newChallengeToken's
// output: "tcv_" and base32 (no padding).
func challengeTokenShape(s string) bool {
	rest, ok := strings.CutPrefix(s, "tcv_")
	if !ok || rest == "" || len(rest) > 64 {
		return false
	}
	for _, r := range rest {
		if (r < 'A' || r > 'Z') && (r < '2' || r > '7') {
			return false
		}
	}
	return true
}
