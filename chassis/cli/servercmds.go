package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/cli/auth"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// Server commands in the help menu.
//
// A chassis may run commands the open-core CLI has no row for: a product
// binary registers them server-side (chassis/clicmd) and `txco <name>` reaches
// them by forwarding. So that they can be found, the server lists them
// (GET /v1/cli, GET /v1/tenants/{t}/cli) and the CLI keeps that list in a
// small cache per (chassis, tenant). The menu reads ONLY the cache: bare
// `txco` stays instant and works offline. The cache is written where the CLI
// is talking to that chassis anyway: after a sign-in, after `whoami`, and
// after a forwarded command succeeds.

// serverCmdsMaxAge is how old a cache may be before a forwarded command's
// success refreshes it. Sign-in and whoami always refresh.
const serverCmdsMaxAge = 24 * time.Hour

// serverCmdsFetchTimeout bounds the refresh. It runs after the user's own
// command has printed, so a slow chassis costs them at most this long.
const serverCmdsFetchTimeout = 3 * time.Second

// serverCmd is one cached command. Operator marks a super-admin command.
type serverCmd struct {
	Name     string `json:"name"`
	Summary  string `json:"summary"`
	Operator bool   `json:"operator,omitempty"`
}

type serverCmdsCache struct {
	Chassis   string      `json:"chassis"`
	Tenant    string      `json:"tenant,omitempty"`
	FetchedAt time.Time   `json:"fetched_at"`
	Commands  []serverCmd `json:"commands"`
}

// serverCmdsPath is the cache file for one (chassis, tenant), under the txco
// home. ok is false when there is no home to keep it in.
func serverCmdsPath(addr, tenant string) (string, bool) {
	home, ok := auth.HomeDir()
	if !ok || addr == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(addr + "\n" + tenant))
	return filepath.Join(home, "cache", "commands", hex.EncodeToString(sum[:8])+".json"), true
}

// loadServerCmds reads the cache for (chassis, tenant). A missing, unreadable
// or mismatched file is simply no cache.
func loadServerCmds(addr, tenant string) (serverCmdsCache, bool) {
	p, ok := serverCmdsPath(addr, tenant)
	if !ok {
		return serverCmdsCache{}, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return serverCmdsCache{}, false
	}
	var c serverCmdsCache
	if json.Unmarshal(b, &c) != nil || c.Chassis != addr || c.Tenant != tenant {
		return serverCmdsCache{}, false
	}
	return c, true
}

// refreshServerCmds asks the chassis for its commands and rewrites the cache.
// With force false it does nothing while the cache is younger than
// serverCmdsMaxAge. Best-effort throughout: it prints nothing and a failure
// leaves the old cache as it was, since this only feeds a help menu.
func refreshServerCmds(target client.Target, force bool) {
	p, ok := serverCmdsPath(target.Addr, target.Tenant)
	if !ok {
		return
	}
	if !force {
		if c, hit := loadServerCmds(target.Addr, target.Tenant); hit && time.Since(c.FetchedAt) < serverCmdsMaxAge {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), serverCmdsFetchTimeout)
	defer cancel()
	c := client.New(target)

	var cmds []serverCmd
	answered := false
	add := func(list []client.CommandInfo, err error, operator bool) {
		switch {
		case err == nil:
			answered = true
			for _, i := range list {
				if i.Summary == "" {
					continue // unadvertised: an alias, or not meant for the menu
				}
				cmds = append(cmds, serverCmd{Name: i.Name, Summary: i.Summary, Operator: operator})
			}
		case errors.Is(err, client.ErrCommandUnsupported), errors.Is(err, client.ErrCommandForbidden):
			// A chassis with no listing, or not ours to see: an empty answer,
			// and worth caching so we do not ask again on every command.
			answered = true
		}
	}
	if target.Tenant != "" {
		list, err := c.ListTenantCommands(ctx, target.Tenant)
		add(list, err, false)
	}
	list, err := c.ListCommands(ctx)
	add(list, err, true)
	if !answered {
		return // unreachable or erroring: keep what we had
	}
	sort.SliceStable(cmds, func(a, b int) bool {
		if cmds[a].Operator != cmds[b].Operator {
			return !cmds[a].Operator
		}
		return cmds[a].Name < cmds[b].Name
	})
	out, err := json.MarshalIndent(serverCmdsCache{
		Chassis: target.Addr, Tenant: target.Tenant, FetchedAt: time.Now().UTC(), Commands: cmds,
	}, "", "  ")
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	tmp := p + ".tmp"
	if os.WriteFile(tmp, append(out, '\n'), 0o600) != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

// refreshServerCmdsFor refreshes the cache for the chassis and tenant a bare
// command would reach given these selector flags (the same resolution the
// forwarder uses).
func refreshServerCmdsFor(globals map[string]string, force bool) {
	addr := globals["addr"]
	if addr == "" {
		addr = globals["url"]
	}
	target := resolveTarget(globals["dir"], globals["target"], addr, globals["user"], globals["pass"], globals["profile"])
	if target.Addr == "" {
		return
	}
	target.Tenant = resolveTenant(globals["tenant"], effectiveProfile(globals["target"], globals["profile"]))
	refreshServerCmds(target, force)
}

// menuServerCmds is what the help menu shows: the cached commands of the
// chassis a bare command would reach from here, and that chassis's host for
// the group's heading. Empty when there is no cache or nothing to list.
func menuServerCmds() (host string, cmds []serverCmd) {
	addr := bareChassisAddr()
	if addr == "" {
		return "", nil
	}
	c, ok := loadServerCmds(addr, resolveTenant("", ""))
	if !ok || len(c.Commands) == 0 {
		return "", nil
	}
	host = addr
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
		host = u.Host
	}
	return host, c.Commands
}

// bareChassisAddr is the admin address a command with no selector flags
// reaches from here: resolveTarget's precedence, without loading a signing
// key. The menu only needs the address, and a key that cannot be loaded is
// not something to warn about on a help screen.
func bareChassisAddr() string {
	if v := os.Getenv("TXCO_ADMIN_ADDR"); v != "" {
		return v
	}
	t := resolveFullTarget("", "")
	if !t.ChassisExplicit {
		if u := auth.ProfileChassisURL(""); u != "" {
			return u
		}
	}
	return t.Chassis
}
