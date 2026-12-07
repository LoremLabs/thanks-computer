package irc

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap/zapcore"

	"github.com/loremlabs/thanks-computer/chassis/config"
	"github.com/loremlabs/thanks-computer/chassis/processor"
	"github.com/loremlabs/thanks-computer/chassis/server/personality/tcp"
)

// TestNoNotebookRefusesChatNotTheNode — a notebook store that failed to
// open costs this node its chat, not its start: the handler is built, each
// connection is told chat is unavailable, and the operator is told why.
func TestNoNotebookRefusesChatNotTheNode(t *testing.T) {
	h := newHarness(t, nil)
	env := h.env
	env.Notebook = nil
	hd, err := newHandler(&processor.Unit{Conf: config.Config{}}, env)
	if err != nil {
		t.Fatalf("newHandler without a notebook: %v; want a handler that refuses chat", err)
	}

	srvEnd, cliEnd := net.Pipe()
	defer cliEnd.Close()
	go func() {
		_ = hd.ServeConn(context.Background(), tcp.RoutedConn{Conn: srvEnd})
		_ = srvEnd.Close()
	}()
	_ = cliEnd.SetReadDeadline(time.Now().Add(2 * time.Second))
	l, err := bufio.NewReader(cliEnd).ReadString('\n')
	if want := "ERROR :Closing link: Chat is unavailable on this server; try again\r\n"; err != nil || l != want {
		t.Fatalf("got %q (%v), want %q", l, err, want)
	}

	var said bool
	for _, e := range h.logs.All() {
		said = said || (e.Level == zapcore.ErrorLevel && strings.Contains(e.Message, "no notebook store"))
	}
	if !said {
		t.Error("nothing logged at error level about the missing notebook store")
	}
}

// TestARelayNeedsASharedNotebook — nodes sharing a network must share its
// logs: with a relay, a node-local notebook store is refused at start, as
// a node-local KV store is.
func TestARelayNeedsASharedNotebook(t *testing.T) {
	h := newHarness(t, nil)
	env := h.env
	env.KVShared, env.NotebookShared = true, false
	_, err := newHandler(&processor.Unit{Conf: config.Config{IRCRelay: "any"}}, env)
	if err == nil || !strings.Contains(err.Error(), "notebook store the nodes share") {
		t.Fatalf("err = %v, want the shared-notebook refusal", err)
	}
}
