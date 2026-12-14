package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestRunRoomUsage(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		var out, errb bytes.Buffer
		if code := runRoom([]string{arg}, &out, &errb); code != 0 {
			t.Fatalf("runRoom %q exit = %d, want 0", arg, code)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("runRoom %q: missing usage; got %q", arg, out.String())
		}
	}
}

func TestRunRoomPipe(t *testing.T) {
	// No message + piped stdin → each line is a message, each reply a line
	// of stdout; a message with no reply writes nothing, and a failed one is
	// said on stderr without ending the rest.
	t.Setenv("TXCO_HOME", t.TempDir())
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tenants/default/rooms/pipe/messages" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("body: %v", err)
		}
		got = append(got, req.Text)
		switch req.Text {
		case "quiet":
			_, _ = w.Write([]byte(`{"message_id":"m"}`))
		case "fail":
			w.WriteHeader(http.StatusGatewayTimeout)
			_, _ = w.Write([]byte(`{"error":"room_timeout"}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"text": "echo: " + req.Text})
		}
	}))
	t.Cleanup(srv.Close)

	rp, wp, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rp.Close()
	go func() {
		_, _ = wp.WriteString("{\"a\":1}\n\nquiet\nfail\n  last  \n")
		wp.Close()
	}()
	old := os.Stdin
	os.Stdin = rp
	defer func() { os.Stdin = old }()

	var out, errb bytes.Buffer
	// No --room: a program's lines go to the room "pipe".
	if code := runRoom([]string{"--addr", srv.URL}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0; stderr %q", code, errb.String())
	}
	if want := "echo: {\"a\":1}\necho: last\n"; out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	if want := []string{`{"a":1}`, "quiet", "fail", "last"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("sent %q, want %q", got, want)
	}
	if !strings.Contains(errb.String(), "room:") {
		t.Errorf("stderr %q, want the failed message said", errb.String())
	}
}
