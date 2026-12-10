package admin

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/loremlabs/thanks-computer/chassis/auth/registry"
	"github.com/loremlabs/thanks-computer/chassis/tenants"
)

// addHostname claims hostname for tenant tenantID, bound to stack.
func addHostname(t *testing.T, c *Controller, tenantID, slug, hostname, stack string) {
	t.Helper()
	body := mustJSON(t, map[string]any{"hostname": hostname, "stack": stack})
	rr := httptest.NewRecorder()
	c.handleCreateHostname(rr, withTenantContext(httptest.NewRequest(http.MethodPost,
		"/v1/tenants/"+slug+"/hostnames", bytes.NewReader(body)), tenantID))
	if rr.Code != http.StatusCreated {
		t.Fatalf("add %s: %d %s", hostname, rr.Code, rr.Body.String())
	}
}

func askDKIM(t *testing.T, c *Controller, tenantID, hostname string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	c.handleHostnameDKIM(rr, mustMuxVarsRequest(t, http.MethodPost,
		"/v1/tenants/default/hostnames/"+hostname+"/dkim", tenantID, map[string]string{"hostname": hostname}))
	return rr
}

type dkimAnswer struct {
	Hostname  string `json:"hostname"`
	Selector  string `json:"selector"`
	PublicKey string `json:"public_key"`
	Created   bool   `json:"created"`
	Published bool   `json:"published"`
	Record    struct {
		Name, Type, Value string
	} `json:"record"`
}

// TestHostnameDKIM — a verified custom hostname of the tenant gets a key of
// its own: the record to publish holds the public half of the key sendmail
// then signs its mail with, as d=<hostname>. Asking again answers the same
// key. Not verified, another tenant's, or under a zone the fleet serves:
// refused, and nothing is keyed.
func TestHostnameDKIM(t *testing.T) {
	c := newHostnameTestController(t)
	addHostname(t, c, "tnt_default", "default", "mail.example.com", "default/web")

	// Not verified yet: refused.
	if rr := askDKIM(t, c, "tnt_default", "mail.example.com"); rr.Code != http.StatusConflict ||
		!strings.Contains(rr.Body.String(), "hostname_not_verified") {
		t.Fatalf("unverified: %d %s", rr.Code, rr.Body.String())
	}
	if _, err := c.pu.RuntimeDB.Exec(
		`UPDATE tenant_hostnames SET verified_at = '2026-12-10T00:00:00Z' WHERE hostname = 'mail.example.com'`); err != nil {
		t.Fatal(err)
	}

	rr := askDKIM(t, c, "tnt_default", "mail.example.com")
	if rr.Code != http.StatusOK {
		t.Fatalf("verified: %d %s", rr.Code, rr.Body.String())
	}
	var got dkimAnswer
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Created || got.Published || got.Selector != tenants.DKIMSelector || got.Record.Name != "txco._domainkey.mail.example.com" ||
		got.Record.Type != "TXT" || got.Record.Value != "v=DKIM1; k=rsa; p="+got.PublicKey {
		t.Fatalf("answer: %+v", got)
	}

	// The key sendmail signs with is the one the record publishes.
	sdid, sel, privPEM, ok, err := tenants.DKIMSignerForDomain(context.Background(), c.pu.RuntimeDB, "mail.example.com", registry.SQLite)
	if err != nil || !ok || sdid != "mail.example.com" || sel != "txco" {
		t.Fatalf("signer: %q %q %v %v", sdid, sel, ok, err)
	}
	block, _ := pem.Decode([]byte(privPEM))
	priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got.Record.Value, "v=DKIM1; k=rsa; p="))
	if err != nil {
		t.Fatal(err)
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		t.Fatal(err)
	}
	if !priv.PublicKey.Equal(pub.(*rsa.PublicKey)) {
		t.Fatal("the record's key isn't the signing key")
	}

	// Again: the same key, not a new one.
	var again dkimAnswer
	rr = askDKIM(t, c, "tnt_default", "mail.example.com")
	_ = json.Unmarshal(rr.Body.Bytes(), &again)
	if rr.Code != http.StatusOK || again.Created || again.PublicKey != got.PublicKey {
		t.Fatalf("again: %d %+v", rr.Code, again)
	}

	// Another tenant's hostname: as if it didn't exist.
	if _, err := c.pu.RuntimeDB.Exec(
		`INSERT INTO tenants (tenant_id, slug, created_at) VALUES ('tnt_other', 'other', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	seedStackForTest(t, c, "tnt_other", "other/web")
	addHostname(t, c, "tnt_other", "other", "other.example.org", "other/web")
	if _, err := c.pu.RuntimeDB.Exec(
		`UPDATE tenant_hostnames SET verified_at = '2026-12-10T00:00:00Z' WHERE hostname = 'other.example.org'`); err != nil {
		t.Fatal(err)
	}
	if rr := askDKIM(t, c, "tnt_default", "other.example.org"); rr.Code != http.StatusNotFound {
		t.Fatalf("another tenant's: %d %s", rr.Code, rr.Body.String())
	}
	if rr := askDKIM(t, c, "tnt_default", "nowhere.example.net"); rr.Code != http.StatusNotFound {
		t.Fatalf("no such hostname: %d", rr.Code)
	}

	// Under a zone the fleet serves (and signs for): refused, unkeyed.
	if _, err := c.pu.RuntimeDB.Exec(
		`INSERT INTO dns_zones (id, tenant_id, origin, mname, rname, created_at, updated_at, verified_at, dkim_selector, dkim_private_pem, dkim_public_b64)
		 VALUES ('dz_test','tnt_default','zone.test','ns1.test.','hostmaster.zone.test.','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','txco','zonekey','zonepub')`,
	); err != nil {
		t.Fatalf("seed zone: %v", err)
	}
	addHostname(t, c, "tnt_default", "default", "app.zone.test", "default/web") // auto-verified: in the tenant's zone
	if rr := askDKIM(t, c, "tnt_default", "app.zone.test"); rr.Code != http.StatusConflict ||
		!strings.Contains(rr.Body.String(), "signed_by_zone") {
		t.Fatalf("under a zone: %d %s", rr.Code, rr.Body.String())
	}
	var zoneHostKey string
	_ = c.pu.RuntimeDB.QueryRow(`SELECT dkim_private_pem FROM tenant_hostnames WHERE hostname = 'app.zone.test'`).Scan(&zoneHostKey)
	if zoneHostKey != "" {
		t.Fatal("a hostname under a zone was keyed")
	}
}
