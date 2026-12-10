package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/loremlabs/thanks-computer/chassis/cli/auth"
	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// runAdminIssuer dispatches `txco admin issuer <list|add|set|enable|disable>`:
// the token issuers the chassis trusts for enrollment.
func runAdminIssuer(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printAdminIssuerUsage(stderr)
		return 2
	}
	switch args[0] {
	case "list", "ls":
		return runAdminIssuerList(args[1:], stdout, stderr)
	case "add":
		return runAdminIssuerWrite("add", args[1:], stdout, stderr)
	case "set":
		return runAdminIssuerWrite("set", args[1:], stdout, stderr)
	case "enable":
		return runAdminIssuerWrite("enable", args[1:], stdout, stderr)
	case "disable":
		return runAdminIssuerWrite("disable", args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printAdminIssuerUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "admin issuer: unknown subcommand %q\n\n", args[0])
		printAdminIssuerUsage(stderr)
		return 2
	}
}

func printAdminIssuerUsage(w io.Writer) {
	banner.PrintLogo(w)
	fmt.Fprint(w, `
Usage:
  txco admin issuer list
  txco admin issuer add     <issuer-url> --audience AUD --prefix PFX [--quota N]
  txco admin issuer set     <issuer-url> [--audience AUD] [--prefix PFX] [--quota N] ...
  txco admin issuer disable <issuer-url>
  txco admin issuer enable  <issuer-url>

A platform issuer signs short tokens for its own subjects: a customer, a
project, an app. A machine holding such a token enrolls a key with
`+"`txco cloud enroll --id-token-file`"+`, and the subject's first enroll creates
its tenant. One subject is one tenant.

What an issuer you add can do, and no more:
  - create tenants, up to --quota, each named with --prefix
  - enroll keys into the tenants its own subjects created

The chassis fetches the issuer's keys from its URL, so add only an issuer
you trust to hold its signing key. Whoever holds that key owns every tenant
the issuer created. A new issuer's quota is 0 until you set one.

The issuer for people is not listed here to change: it is the chassis's
--cloud-oauth-issuer setting. `+"`list`"+` shows it, marked "settings".

All of these need a super_admin signing profile.
`)
}

// issuerFlags are the connection flags every `admin issuer` verb takes.
type issuerFlags struct {
	addr, target, user, pass, profile *string
}

func addIssuerFlags(fs *flag.FlagSet) issuerFlags {
	return issuerFlags{
		addr:    fs.String("addr", "", "chassis admin endpoint (overrides the active profile's chassis URL)"),
		target:  fs.String("target", "", "workspace target name"),
		user:    fs.String("user", "", "basic-auth user"),
		pass:    fs.String("pass", "", "basic-auth password"),
		profile: fs.String("profile", "", "signing profile (defaults to the active profile)"),
	}
}

func runAdminIssuerList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("admin issuer list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	conn := addIssuerFlags(fs)
	asJSON := fs.Bool("json", false, "print the list as JSON")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprint(stderr, "\nUsage: txco admin issuer list [flags]\n\nList the token issuers this chassis trusts for enrollment.\n\nFlags:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	clientTarget := resolveTarget(".", *conn.target, *conn.addr, *conn.user, *conn.pass, *conn.profile)
	issuers, err := client.New(clientTarget).ListIssuers(context.Background())
	if err != nil {
		auth.PrintCLIError(stderr, requestErrorMessage("admin issuer list", clientTarget, *conn.profile, err))
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(issuers)
		return 0
	}
	if len(issuers) == 0 {
		fmt.Fprintln(stdout, "No issuer is trusted: enrollment by id_token is off on this chassis.")
		fmt.Fprintln(stdout, "Add a platform issuer with: txco admin issuer add <issuer-url> --audience AUD --prefix PFX")
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ISSUER\tSOURCE\tENABLED\tAUDIENCE\tPREFIX\tTENANTS\tTOKEN\tKEY CLAIM")
	for _, is := range issuers {
		if is.Source == "settings" {
			fmt.Fprintf(tw, "%s\tsettings\tyes\t%s\t-\t%d\t-\t-\n", is.Issuer, dash(is.Audience), is.Tenants)
			continue
		}
		fmt.Fprintf(tw, "%s\ttable\t%s\t%s\t%s\t%d of %d\t%ds\t%s\n",
			is.Issuer, yesNo(is.Enabled), is.Audience, is.SlugPrefix,
			is.Tenants, is.TenantQuota, is.MaxTokenSeconds, yesNo(is.RequireKeyClaim))
	}
	_ = tw.Flush()
	return 0
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// runAdminIssuerWrite is add, set, enable and disable: each sends the
// settings the flags name for one issuer.
func runAdminIssuerWrite(verb string, args []string, stdout, stderr io.Writer) int {
	name := "admin issuer " + verb
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	conn := addIssuerFlags(fs)
	yes := fs.Bool("yes", false, "skip the confirmation prompt before modifying a non-local chassis")

	// Settings are flags only on add and set; enable and disable take none.
	var audience, jwksURI, prefix *string
	var quota, tokenSeconds *int
	var keyClaim *bool
	settings := verb == "add" || verb == "set"
	if settings {
		audience = fs.String("audience", "", "the `aud` this issuer's tokens must name (required on add)")
		jwksURI = fs.String("jwks-uri", "", "where the issuer's keys are; empty reads it from the issuer's discovery document")
		prefix = fs.String("prefix", "", "what every tenant slug this issuer creates must start with, e.g. op- (required on add)")
		quota = fs.Int("quota", 0, "the most tenants this issuer may create; 0 lets it create none")
		tokenSeconds = fs.Int("token-seconds", 300, "the longest token lifetime accepted, exp minus iat, 1 to 3600")
		keyClaim = fs.Bool("key-claim", true, "require a token to name the key being enrolled (cnf.jkt); turn off only for an issuer that cannot")
	}
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		switch verb {
		case "add":
			fmt.Fprint(stderr, `
Usage: txco admin issuer add <issuer-url> --audience AUD --prefix PFX [flags]

Trust a platform's token issuer. Its subjects can then enroll keys, and each
subject's first enroll creates a tenant whose slug starts with --prefix, up
to --quota tenants. The quota is 0 until you set one.

Flags:
`)
		case "set":
			fmt.Fprint(stderr, `
Usage: txco admin issuer set <issuer-url> [flags]

Change a platform issuer's settings. A flag you leave out keeps its value.

Flags:
`)
		default:
			fmt.Fprintf(stderr, "\nUsage: txco admin issuer %s <issuer-url> [flags]\n\n", verb)
			if verb == "disable" {
				fmt.Fprint(stderr, "Stop trusting a platform issuer's tokens. Its tenants and the keys already\nenrolled keep working; no new key enrolls and no new tenant is created.\n\nFlags:\n")
			} else {
				fmt.Fprint(stderr, "Trust a disabled platform issuer's tokens again.\n\nFlags:\n")
			}
		}
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		auth.PrintCLIErrorf(stderr, "%s: <issuer-url> is required", name)
		return 2
	}
	issuer := strings.TrimSpace(fs.Arg(0))
	if err := fs.Parse(fs.Args()[1:]); err != nil { // allow flags after the issuer
		return 2
	}
	if fs.NArg() > 0 {
		auth.PrintCLIErrorf(stderr, "%s: unexpected argument %q", name, fs.Arg(0))
		return 2
	}

	req := client.IssuerWrite{Issuer: issuer}
	// Send only what was given, so a set changes nothing else and an add
	// takes the chassis's defaults.
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if settings {
		if given["audience"] {
			req.Audience = audience
		}
		if given["jwks-uri"] {
			req.JWKSURI = jwksURI
		}
		if given["prefix"] {
			req.SlugPrefix = prefix
		}
		if given["quota"] {
			req.TenantQuota = quota
		}
		if given["token-seconds"] {
			req.MaxTokenSeconds = tokenSeconds
		}
		if given["key-claim"] {
			req.RequireKeyClaim = keyClaim
		}
	}
	switch verb {
	case "add":
		if !given["audience"] || !given["prefix"] {
			auth.PrintCLIErrorf(stderr, "%s: --audience and --prefix are required", name)
			return 2
		}
	case "set":
		if len(given) == 0 || !(given["audience"] || given["jwks-uri"] || given["prefix"] || given["quota"] || given["token-seconds"] || given["key-claim"]) {
			auth.PrintCLIErrorf(stderr, "%s: name at least one setting to change", name)
			return 2
		}
	case "enable", "disable":
		on := verb == "enable"
		req.Enabled = &on
	}

	clientTarget := resolveTarget(".", *conn.target, *conn.addr, *conn.user, *conn.pass, *conn.profile)
	if err := confirmMutation(resolveTargetLabel(".", *conn.target, *conn.addr, *conn.profile), clientTarget.Addr, clientTarget.Tenant, *yes, false, stderr); err != nil {
		auth.PrintCLIErrorf(stderr, "%s: %v", name, err)
		return 1
	}
	cl := client.New(clientTarget)
	var (
		is  *client.Issuer
		err error
	)
	if verb == "add" {
		is, err = cl.AddIssuer(context.Background(), req)
	} else {
		is, err = cl.SetIssuer(context.Background(), req)
	}
	if err != nil {
		auth.PrintCLIError(stderr, requestErrorMessage(name, clientTarget, *conn.profile, err))
		return 1
	}

	switch verb {
	case "add":
		fmt.Fprintf(stdout, "Trusted issuer %s\n", is.Issuer)
	case "disable":
		fmt.Fprintf(stdout, "Disabled issuer %s. Its tokens are refused; tenants and keys it already has keep working.\n", is.Issuer)
		return 0
	case "enable":
		fmt.Fprintf(stdout, "Enabled issuer %s\n", is.Issuer)
	default:
		fmt.Fprintf(stdout, "Changed issuer %s\n", is.Issuer)
	}
	fmt.Fprintf(stdout, "  audience:   %s\n", is.Audience)
	fmt.Fprintf(stdout, "  prefix:     %s\n", is.SlugPrefix)
	fmt.Fprintf(stdout, "  tenants:    %d of %d\n", is.Tenants, is.TenantQuota)
	fmt.Fprintf(stdout, "  token:      at most %ds\n", is.MaxTokenSeconds)
	fmt.Fprintf(stdout, "  key claim:  %s\n", map[bool]string{true: "required", false: "not required"}[is.RequireKeyClaim])
	if is.JWKSURI != "" {
		fmt.Fprintf(stdout, "  keys:       %s\n", is.JWKSURI)
	}
	if !is.Enabled {
		fmt.Fprintln(stdout, "  enabled:    no")
	}
	if verb == "add" && is.TenantQuota == 0 {
		fmt.Fprintf(stdout, "\nIt can create no tenants yet. Set a quota with:\n  txco admin issuer set %s --quota N\n", is.Issuer)
	}
	return 0
}
