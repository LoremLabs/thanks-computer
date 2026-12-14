package proxytlv

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealCaddy runs proxy_custody inside a Caddy built with this module,
// when there is one to run:
//
//	PROXYTLV_CADDY=/path/to/caddy go test -run TestRealCaddy ./...
//
// It is the handler as an edge runs it: a Caddyfile, a listener, real
// sockets on both sides. A client is held through its upstream's node
// being replaced, then through Caddy reloading its config, then through
// another node; and the handler's metrics say so.
func TestRealCaddy(t *testing.T) {
	bin := os.Getenv("PROXYTLV_CADDY")
	if bin == "" {
		t.Skip("PROXYTLV_CADDY is not set: no Caddy to run")
	}
	u := newUpstream(t)
	port := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	front, admin := port(), port()
	config := func(wait string) string {
		return fmt.Sprintf(`{
	admin %s
	layer4 {
		%s {
			route {
				proxy_custody %s {
					wait     %s
					max_held 100
				}
			}
		}
	}
}
`, admin, front, u.addr, wait)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "Caddyfile")
	if err := os.WriteFile(file, []byte(config("5s")), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "run", "--config", file, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir, "HOME="+dir)
	var logs strings.Builder
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("caddy said:\n%s", logs.String())
		}
	})

	var client net.Conn
	for i := 0; ; i++ {
		c, err := net.Dial("tcp", front)
		if err == nil {
			client = c
			break
		}
		if i > 100 {
			t.Fatalf("caddy never listened: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(20 * time.Second))
	r := bufio.NewReader(client)
	n := 0
	say := func(lines int) {
		t.Helper()
		for range lines {
			n++
			fmt.Fprintf(client, "line %d\n", n)
			line, err := r.ReadString('\n')
			if want := fmt.Sprintf("%d line %d\n", n, n); line != want {
				t.Fatalf("got %q (%v), want %q", line, err, want)
			}
		}
	}
	metric := func(name string) string {
		t.Helper()
		resp, err := http.Get("http://" + admin + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		for _, l := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(l, name+" ") {
				return strings.TrimPrefix(l, name+" ")
			}
		}
		return ""
	}

	say(20)
	u.replace()
	say(20)

	// A reload: a new config, a new handler. The connection is the old
	// handler's, and goes on.
	if err := os.WriteFile(file, []byte(config("6s")), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, "reload", "--config", file, "--adapter", "caddyfile", "--address", admin).CombinedOutput()
	if err != nil {
		t.Fatalf("caddy reload: %v\n%s", err, out)
	}
	say(20)
	u.replace()
	say(20)

	u.mu.Lock()
	served := fmt.Sprint(u.served)
	source := u.headers[0].SourceAddr.String()
	u.mu.Unlock()
	if served != "[0 1 2]" {
		t.Errorf("served by nodes %s, want each of three once", served)
	}
	if source != client.LocalAddr().String() {
		t.Errorf("the node was told the client is %s; it is %s", source, client.LocalAddr())
	}
	// A second client is the reloaded config's: both are counted.
	other, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_ = other.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(other, "hello\n")
	if line, _ := bufio.NewReader(other).ReadString('\n'); line != "1 hello\n" {
		t.Fatalf("a second client got %q", line)
	}
	if got := metric("caddy_layer4_proxy_custody_held"); got != "2" {
		t.Errorf("held = %q, want 2", got)
	}
}
