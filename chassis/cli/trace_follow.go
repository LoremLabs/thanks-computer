package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tidwall/gjson"

	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

const (
	// followBacklog is how many earlier traces --follow starts with, as
	// tail -f does, when neither --limit nor --since says.
	followBacklog = 10
	// followSeenMax bounds the traces remembered as shown. It is above what
	// a chassis replays to a client that starts over (1024).
	followSeenMax = 4096
	// followReplayMax bounds the answers read as backlog, so that a chassis
	// too busy to pause does not hold the first line back.
	followReplayMax = 30
	followPollLimit = 200
	followNameMax   = 32 // a client name's column
	followNameWait  = time.Second
)

// Variables, so that tests need not wait.
var (
	followWait       = 15 * time.Second       // how long one ask waits for a trace
	followReplayWait = 250 * time.Millisecond // the same, reading the backlog
	followPollEvery  = 2 * time.Second        // between lists, with no live stream
	followRetryMin   = 500 * time.Millisecond
	followRetryMax   = 15 * time.Second
)

// traceFollower prints traces as they finish, a line each: `txco trace -f`.
type traceFollower struct {
	c              *client.Client
	stdout, stderr io.Writer
	asJSON         bool
	showTenant     bool
	grep           string
	since          time.Time                                       // the backlog's start; zero: the last `backlog`
	backlog        int                                             // how many earlier traces to show; < 0: all of them
	resolve        bool                                            // show clients by name
	lookup         func(context.Context, string) ([]string, error) // nil: the system's reverse DNS

	names map[string]string // a client's address → its name, "" for none

	seen  map[string]bool
	order []string // seen's keys, oldest first
}

// run follows until ctx ends. The first answer settles whether it can: an
// error there is returned. Later ones are outages, and it asks again.
func (f *traceFollower) run(ctx context.Context) int {
	err := f.stream(ctx)
	if errors.Is(err, client.ErrTraceStreamUnavailable) {
		fmt.Fprintf(f.stderr, "trace: %v; listing its traces every %s instead\n", err, followPollEvery)
		err = f.poll(ctx)
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(f.stderr, "trace: %v\n", err)
		return 1
	}
	return 0
}

func (f *traceFollower) stream(ctx context.Context) error {
	var cursor string
	var early []client.TraceStreamEvent
	for i := 0; i < followReplayMax; i++ {
		b, err := f.c.TraceStream(ctx, cursor, followReplayWait)
		if err != nil {
			return err
		}
		if b == nil {
			break
		}
		early = append(early, f.fresh(b.Events, true)...)
		if f.backlog >= 0 && len(early) > f.backlog {
			early = append([]client.TraceStreamEvent(nil), early[len(early)-f.backlog:]...)
		}
		cursor = b.NextCursor
	}
	f.print(early)

	var longest time.Duration // the longest wait that ended with nothing
	return f.retrying(ctx, func() error {
		start := time.Now()
		b, err := f.c.TraceStream(ctx, cursor, followWait)
		if err != nil {
			// A cursor is only good on the chassis process that gave it, and
			// a restarted one would skip what it counts below. Start over:
			// what it replays has been seen.
			cursor = ""
			return err
		}
		if b == nil {
			took := time.Since(start)
			if took < longest/2 {
				cursor = "" // cut short: the chassis is stopping
			}
			longest = max(longest, took)
			if took < 100*time.Millisecond {
				sleepCtx(ctx, followRetryMin)
			}
			return nil
		}
		f.print(f.fresh(b.Events, true))
		cursor = b.NextCursor
		return nil
	})
}

// poll follows a chassis with no live stream by listing its traces.
func (f *traceFollower) poll(ctx context.Context) error {
	var etag string
	list := func() ([]client.TraceStreamEvent, error) {
		// The chassis greps here: a summary does not hold what it searches.
		resp, tag, same, err := f.c.ListTracesETag(ctx, client.TraceListQuery{
			Limit: followPollLimit, Grep: f.grep, Since: f.since}, etag)
		if err != nil || same {
			return nil, err
		}
		etag = tag
		var evs []client.TraceStreamEvent
		for i := len(resp.Traces) - 1; i >= 0; i-- { // newest first → oldest first
			t := resp.Traces[i]
			if t.FinishedAt == "" && t.Status == "in-flight" {
				continue
			}
			raw, err := json.Marshal(t)
			if err != nil {
				return nil, err
			}
			evs = append(evs, client.TraceStreamEvent{TraceSummary: t, Raw: raw})
		}
		return f.fresh(evs, false), nil
	}
	early, err := list()
	if err != nil {
		return err
	}
	if f.backlog >= 0 && len(early) > f.backlog {
		early = early[len(early)-f.backlog:]
	}
	f.print(early)
	return f.retrying(ctx, func() error {
		sleepCtx(ctx, followPollEvery)
		evs, err := list()
		f.print(evs)
		return err
	})
}

// retrying calls step until ctx ends, or it fails in a way asking again
// cannot mend. It says once that the chassis is lost, and once that it is back.
func (f *traceFollower) retrying(ctx context.Context, step func() error) error {
	backoff := followRetryMin
	down := false
	for ctx.Err() == nil {
		err := step()
		if ctx.Err() != nil {
			break
		}
		if err == nil {
			if down {
				fmt.Fprintln(f.stderr, "trace: connected again")
			}
			down, backoff = false, followRetryMin
			continue
		}
		var he *client.HTTPError
		if errors.As(err, &he) && (he.StatusCode == http.StatusUnauthorized ||
			he.StatusCode == http.StatusForbidden || he.Code == "tenant_not_found") {
			return err
		}
		if !down {
			fmt.Fprintf(f.stderr, "trace: %v (trying again)\n", err)
			down = true
		}
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, followRetryMax)
	}
	return nil
}

// fresh is the events not seen before that the flags ask for.
func (f *traceFollower) fresh(evs []client.TraceStreamEvent, grep bool) []client.TraceStreamEvent {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	var out []client.TraceStreamEvent
	for _, ev := range evs {
		key := ev.RID + " " + ev.FinishedAt
		if f.seen[key] {
			continue
		}
		f.seen[key] = true
		f.order = append(f.order, key)
		if len(f.order) > followSeenMax {
			delete(f.seen, f.order[0])
			f.order = f.order[1:]
		}
		if !f.since.IsZero() {
			if t, err := time.Parse(time.RFC3339Nano, ev.StartedAt); err == nil && t.Before(f.since) {
				continue
			}
		}
		if grep && f.grep != "" && !rawContains(ev.Raw, f.grep) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// jsonHTML undoes the escapes Go's encoder adds, so that a grep for a&b
// finds it.
var jsonHTML = strings.NewReplacer(`\u0026`, "&", `\u003c`, "<", `\u003e`, ">")

func rawContains(raw []byte, text string) bool {
	return strings.Contains(strings.ToLower(jsonHTML.Replace(string(raw))), strings.ToLower(text))
}

func (f *traceFollower) print(evs []client.TraceStreamEvent) {
	if f.resolve && !f.asJSON {
		f.nameClients(evs)
	}
	for _, ev := range evs {
		if f.asJSON {
			var b bytes.Buffer
			if json.Compact(&b, ev.Raw) == nil {
				b.WriteByte('\n')
				_, _ = f.stdout.Write(b.Bytes())
			}
			continue
		}
		fmt.Fprintln(f.stdout, f.line(ev))
	}
}

// line is one trace: when it finished, its rid, whose it was, where it came
// from and went, how it ended, how long it took, its client, and what it was.
func (f *traceFollower) line(ev client.TraceStreamEvent) string {
	at := ev.FinishedAt
	if at == "" {
		at = ev.StartedAt
	}
	clock := "--:--:--"
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		clock = t.Local().Format("15:04:05")
	}
	dur := "--"
	if ev.DurationMs != nil {
		dur = fmt.Sprintf("%dms", *ev.DurationMs)
	}
	tenant := ""
	if f.showTenant {
		tenant = fmt.Sprintf("%-15s ", truncate(ev.Tenant, 15))
	}
	s := fmt.Sprintf("%s %-21s %s%-8s %-25s %-9s %8s  %s %s", clock, ev.RID, tenant,
		truncate(ev.Src, 8), truncate(routeOrStack(ev.Route, ev.Stack), 25),
		ev.Status, dur, f.client(ev), truncate(traceAbout(ev.Tags), traceAboutMax))
	if ev.Error != "" {
		s = strings.TrimRight(s, " ") + "  " + truncate(ev.Error, 120)
	}
	return strings.TrimRight(oneLine(s), " ")
}

// clientIP is the address the chassis stamped on the request, "" for a trace
// with none (cron) or without its input (summary mode, a sampled source, a
// chassis with no live stream).
func clientIP(ev client.TraceStreamEvent) string {
	return gjson.GetBytes(ev.Raw, `in._txc.client.ip`).String()
}

func (f *traceFollower) client(ev client.TraceStreamEvent) string {
	ip := clientIP(ev)
	if ip == "" {
		ip = "-"
	}
	if !f.resolve {
		return fmt.Sprintf("%-15s", ip)
	}
	if name := f.names[ip]; name != "" {
		ip = name
		// The end of a name says whose it is.
		if rs := []rune(ip); len(rs) > followNameMax {
			ip = "…" + string(rs[len(rs)-followNameMax+1:])
		}
	}
	return fmt.Sprintf("%-*s", followNameMax, ip)
}

// nameClients looks up the names of evs' clients, all at once, each address
// one time. A private address is nobody's to name, and one that does not
// answer in time stays an address.
func (f *traceFollower) nameClients(evs []client.TraceStreamEvent) {
	if f.names == nil || len(f.names) > followSeenMax {
		f.names = map[string]string{}
	}
	lookup := f.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupAddr
	}
	ctx, cancel := context.WithTimeout(context.Background(), followNameWait)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	asked := map[string]bool{}
	for _, ev := range evs {
		ip := clientIP(ev)
		addr, err := netip.ParseAddr(ip)
		if err != nil || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || asked[ip] {
			continue
		}
		mu.Lock()
		_, known := f.names[ip]
		mu.Unlock()
		if known {
			continue
		}
		asked[ip] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := ""
			if names, err := lookup(ctx, ip); err == nil && len(names) > 0 {
				name = strings.TrimSuffix(names[0], ".")
			}
			mu.Lock()
			f.names[ip] = name
			mu.Unlock()
		}()
	}
	wg.Wait()
}

// oneLine keeps a trace to its line, and its words, some of them a
// stranger's, from steering the terminal.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
