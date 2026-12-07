package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

// The issuing node answers an HTTP-01 fetch with a live http-01
// challenge's token, and 404s anything else without a hint.
func TestHandleVerifyToken(t *testing.T) {
	c := verifyFixture(t)
	token := func(method string) string {
		var tok string
		if err := c.pu.RuntimeDB.QueryRow(
			`SELECT token FROM tenant_hostname_challenges WHERE method = ? AND revoked_at IS NULL`, method).Scan(&tok); err != nil {
			t.Fatal(err)
		}
		return tok
	}
	get := func(tok string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := mux.SetURLVars(httptest.NewRequest(http.MethodGet, verifyTokenPrefix+tok, nil), map[string]string{"token": tok})
		c.handleVerifyToken(rr, req)
		return rr
	}

	http01 := token("http-01")
	rr := get(http01)
	if rr.Code != http.StatusOK || rr.Body.String() != http01 || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("live http-01 token: %d %q %v", rr.Code, rr.Body.String(), rr.Header())
	}

	for name, tok := range map[string]string{
		"a dns-txt challenge's": token("dns-txt"),
		"an unknown one":        "tcv_" + strings.Repeat("A", 32),
		"not a token":           "x",
		"lower case":            strings.ToLower(http01),
		"bare prefix":           "tcv_",
		"too long":              "tcv_" + strings.Repeat("A", 65),
	} {
		if rr := get(tok); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "tcv_") {
			t.Errorf("%s: %d %q", name, rr.Code, rr.Body.String())
		}
	}

	if _, err := c.pu.RuntimeDB.Exec(
		`UPDATE tenant_hostname_challenges SET expires_at = '2026-01-02T00:00:00Z' WHERE method = 'http-01'`); err != nil {
		t.Fatal(err)
	}
	if rr := get(http01); rr.Code != http.StatusNotFound {
		t.Errorf("expired: %d", rr.Code)
	}
}
