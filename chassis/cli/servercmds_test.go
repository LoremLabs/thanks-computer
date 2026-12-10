package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// cmdServer is a chassis that lists commands: the tenant's to anyone, the
// operator's only when operator is true (else 403, as for a tenant's key).
func cmdServer(t *testing.T, operator bool, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if hits != nil {
			*hits++
		}
		switch r.URL.Path {
		case "/v1/tenants/acme/cli":
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": []map[string]string{
				{"name": "credits", "summary": "Show the balance"},
				{"name": "credit"}, // an alias: no summary, not for the menu
			}})
		case "/v1/cli":
			if !operator {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "capability_denied"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": []map[string]string{
				{"name": "inventory", "summary": "List the fleet"},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestRefreshServerCmdsForATenant(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	hits := 0
	srv := cmdServer(t, false, &hits)
	defer srv.Close()
	target := client.Target{Addr: srv.URL, Tenant: "acme"}

	refreshServerCmds(target, false)
	c, ok := loadServerCmds(srv.URL, "acme")
	if !ok {
		t.Fatal("no cache written")
	}
	if len(c.Commands) != 1 || c.Commands[0].Name != "credits" || c.Commands[0].Operator {
		t.Fatalf("cache = %+v, want only the tenant's summarised command", c.Commands)
	}

	// Fresh: a second non-forced refresh asks nothing.
	before := hits
	refreshServerCmds(target, false)
	if hits != before {
		t.Errorf("a fresh cache was refetched (%d more requests)", hits-before)
	}
	// Forced: it asks again.
	refreshServerCmds(target, true)
	if hits == before {
		t.Errorf("a forced refresh asked nothing")
	}
	// Another tenant on the same chassis has its own cache.
	if _, ok := loadServerCmds(srv.URL, "globex"); ok {
		t.Errorf("one tenant's cache answered for another")
	}
}

func TestRefreshServerCmdsForAnOperator(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	srv := cmdServer(t, true, nil)
	defer srv.Close()
	refreshServerCmds(client.Target{Addr: srv.URL, Tenant: "acme"}, true)
	c, _ := loadServerCmds(srv.URL, "acme")
	if len(c.Commands) != 2 || c.Commands[0].Name != "credits" || !c.Commands[1].Operator || c.Commands[1].Name != "inventory" {
		t.Fatalf("cache = %+v, want the tenant's command, then the operator's", c.Commands)
	}
}

// A chassis that cannot be reached leaves the cache as it was; one that has
// no listing (open core, an older release) caches an empty answer.
func TestRefreshServerCmdsKeepsAndEmpties(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	srv := cmdServer(t, false, nil)
	target := client.Target{Addr: srv.URL, Tenant: "acme"}
	refreshServerCmds(target, true)
	srv.Close()
	refreshServerCmds(target, true)
	if c, ok := loadServerCmds(srv.URL, "acme"); !ok || len(c.Commands) != 1 {
		t.Fatalf("an unreachable chassis cleared the cache: ok=%v %+v", ok, c.Commands)
	}

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed) // POST-only /cli routes
	}))
	defer old.Close()
	refreshServerCmds(client.Target{Addr: old.URL, Tenant: "acme"}, true)
	c, ok := loadServerCmds(old.URL, "acme")
	if !ok || len(c.Commands) != 0 {
		t.Fatalf("a chassis with no listing: ok=%v %+v, want an empty cache", ok, c.Commands)
	}
	if time.Since(c.FetchedAt) > time.Minute {
		t.Errorf("fetched_at not stamped: %v", c.FetchedAt)
	}
}

// The menu prints a group for the chassis's own commands from the cache
// alone, and no group when the chassis adds none.
func TestUsageListsServerCommands(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	t.Chdir(t.TempDir()) // no workspace txco.yaml to pick a target
	srv := cmdServer(t, true, nil)
	t.Setenv("TXCO_ADMIN_ADDR", srv.URL)
	tenant := resolveTenant("", "")

	var before bytes.Buffer
	printUsage(&before)
	if strings.Contains(before.String(), "From ") {
		t.Fatalf("a group printed with no cache:\n%s", before.String())
	}

	// Serve the same lists under whatever tenant a bare command resolves to.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/tenants/" + tenant + "/cli":
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": []map[string]string{{"name": "credits", "summary": "Show the balance"}}})
		case "/v1/cli":
			_ = json.NewEncoder(w).Encode(map[string]any{"commands": []map[string]string{{"name": "inventory", "summary": "List the fleet"}}})
		}
	})
	refreshServerCmdsFor(map[string]string{}, true)
	srv.Close() // the menu must not need the network

	var after bytes.Buffer
	printUsage(&after)
	got := after.String()
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, want := range []string{"From " + host, "credits", "Show the balance", "inventory", "List the fleet (operator)"} {
		if !strings.Contains(got, want) {
			t.Errorf("menu is missing %q:\n%s", want, got[strings.Index(got, "Available"):])
		}
	}
}

// `txco credit` as a tenant: the operator endpoint refuses (403), so the
// tenant's own command of that name runs.
func TestForwardForbiddenFallsToTenant(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/v1/cli":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "capability_denied"})
		case "/v1/tenants/acme/cli":
			_ = json.NewEncoder(w).Encode(map[string]any{"stdout": "balance\n", "exit": 0})
		}
	}))
	defer srv.Close()
	var out, errb bytes.Buffer
	status, ok := forwardToServer("credit", []string{"--addr", srv.URL, "--tenant", "acme"}, &out, &errb)
	if !ok || status != 0 || out.String() != "balance\n" {
		t.Fatalf("status=%d ok=%v out=%q stderr=%q", status, ok, out.String(), errb.String())
	}
}

// An operator's command with no tenant counterpart: the refusal is shown,
// with where to look, and not "unknown subcommand".
func TestForwardForbiddenWithNoTenantCommand(t *testing.T) {
	t.Setenv("TXCO_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/cli" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "capability_denied"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	var out, errb bytes.Buffer
	status, ok := forwardToServer("inventory", []string{"--addr", srv.URL, "--tenant", "acme"}, &out, &errb)
	if !ok || status != 1 {
		t.Fatalf("status=%d ok=%v, want 1/true", status, ok)
	}
	if !strings.Contains(errb.String(), "operator's command") || !strings.Contains(errb.String(), "`inventory`") {
		t.Errorf("stderr = %q, want the refusal and the hint", errb.String())
	}
}
