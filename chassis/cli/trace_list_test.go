package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rivo/tview"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

func TestTraceAbout(t *testing.T) {
	cases := []struct {
		tags map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{"about": "GET www.example.com/pricing"}, "GET www.example.com/pricing"},
		{map[string]string{"about": "PRIVMSG #design", "tcp.conn": "c1"}, "PRIVMSG #design tcp.conn=c1"},
		{map[string]string{"run": "r1", "pony": "juniper"}, "pony=juniper run=r1"},
	}
	for _, c := range cases {
		if got := traceAbout(c.tags); got != c.want {
			t.Errorf("traceAbout(%v) = %q, want %q", c.tags, got, c.want)
		}
	}
}

// The plain list shows whose each trace is and what its request was, for any
// caller: the columns come from the list the chassis answers.
func TestTraceListPlainShowsTenantAndAbout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/traces/requests.json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"traces":[
			{"rid":"CiE1","tenant":"onepony","src":"http","route":"www/0","status":"ok","duration_ms":12,
			 "tags":{"about":"GET www.example.com/pricing"}},
			{"rid":"CiE2","tenant":"pausing","src":"irc","route":"chat/_irc/0","status":"error",
			 "tags":{"about":"PRIVMSG #design","tcp.conn":"CiE0"}},
			{"rid":"CiE3","tenant":"default","src":"cron","route":"_cron/0","status":"ok"}
		],"total":3}`))
	}))
	defer srv.Close()

	var out, errb bytes.Buffer
	c := client.New(client.Target{Addr: srv.URL, Tenant: "default"})
	if code := runTraceListMode(c, &out, &errb, true, false, client.TraceListQuery{}, 0); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("want a heading, a header and 3 rows, got:\n%s", out.String())
	}
	header := strings.Fields(lines[1])
	if strings.Join(header, " ") != "rid tenant src stack started dur status about" {
		t.Errorf("header = %q", lines[1])
	}
	for i, want := range [][]string{
		{"CiE1", "onepony", "http", "www/0", "GET www.example.com/pricing"},
		{"CiE2", "pausing", "irc", "chat/_irc/0", "PRIVMSG #design tcp.conn=CiE0"},
		{"CiE3", "default", "cron", "_cron/0"},
	} {
		row := lines[i+2]
		for _, w := range want {
			if !strings.Contains(row, w) {
				t.Errorf("row %d %q lacks %q", i, row, w)
			}
		}
	}
	// about is the last column: nothing follows it.
	if !strings.HasSuffix(lines[2], "GET www.example.com/pricing") {
		t.Errorf("about is not the last column: %q", lines[2])
	}
}

func TestFillTracesTableShowsTenantAndAbout(t *testing.T) {
	table := tview.NewTable()
	fillTracesTable(table, []client.TraceSummary{{
		RID: "CiE1", Tenant: "onepony", Src: "http", Route: "www/0", Status: "ok",
		Tags: map[string]string{"about": "GET [::1]/x"},
	}})
	if got := table.GetCell(0, 1).Text; got != "tenant" {
		t.Errorf("column 1 header = %q", got)
	}
	if got := table.GetCell(0, 7).Text; got != "about" {
		t.Errorf("column 7 header = %q", got)
	}
	if got := table.GetCell(1, 1).Text; got != "onepony" {
		t.Errorf("tenant cell = %q", got)
	}
	// A bracket in a request is text, not a tview color tag.
	if got := table.GetCell(1, 7).Text; got != tview.Escape("GET [::1]/x") {
		t.Errorf("about cell = %q", got)
	}
}
