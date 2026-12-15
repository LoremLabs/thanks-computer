package auth

// Tenant-scoped CLI for the per-tenant secret store. Dispatched
// from runTenantCmd ("auth tenant"). Operator-supplied values (set,
// rotate) come from a pipe or file on stdin, whole, or a hidden TTY
// prompt — never the command line (readSecretValue).
// Generated values (generate, rotate --generate) are printed exactly
// once.
//
// See internal docs/todo-secret-store.md §6 (CLI surface).
//
// The operator-level master-key command (`txco auth secrets init`)
// lives in secrets_cmd.go — different scope, different file.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/cli/client"
)

// runTenantSecrets dispatches `txco auth tenant secrets <sub>`.
func runTenantSecrets(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printTenantSecretsUsage(stdout)
		return 0
	}
	switch args[0] {
	case "set":
		return runSecretsSet(args[1:], stdout, stderr)
	case "generate", "gen":
		return runSecretsGenerate(args[1:], stdout, stderr)
	case "rotate":
		return runSecretsRotate(args[1:], stdout, stderr)
	case "list", "ls":
		return runSecretsList(args[1:], stdout, stderr)
	case "show":
		return runSecretsShow(args[1:], stdout, stderr)
	case "policy":
		return runSecretsPolicy(args[1:], stdout, stderr)
	case "describe":
		return runSecretsDescribe(args[1:], stdout, stderr)
	case "revoke", "rm":
		return runSecretsRevoke(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printTenantSecretsUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "auth tenant secrets: unknown subcommand %q\n\n", args[0])
		printTenantSecretsUsage(stderr)
		return 2
	}
}

func printTenantSecretsUsage(w io.Writer) {
	banner.PrintLogo(w)
	fmt.Fprint(w, `
Usage: txco auth tenant secrets <command> [flags]

Manage per-tenant secrets (Stripe API keys, OAuth tokens, signing
keys, etc.). Secrets are referenced by name from txcl ops via the
WITH clause; the value never leaves the chassis process.

Available commands:
  set NAME [--tenant SLUG] [--stack S] [--description STR]
                                  Store an operator-supplied value: all
                                  of stdin when piped (< FILE keeps a
                                  multi-line value such as a PEM key), or
                                  one hidden line at a TTY prompt.
                                  Creates if absent, rotates if present.
                                  Piped to a remote chassis needs --yes.
  generate NAME [--tenant SLUG] [--stack S] [--byte-len N]
                                  Mint a fresh random value (default 32B);
                                  print the value ONCE and store it.
  rotate NAME [--tenant SLUG] [--stack S] [--generate] [--byte-len N]
                                  Rotate to a new value. Operator-supplied
                                  by default (stdin or TTY prompt, as for
                                  set); --generate mints random and prints
                                  once.
  list [--tenant SLUG]            List active secrets in a tenant (metadata
                                  only — values are NEVER shown).
  show NAME [--tenant SLUG] [--stack S]
                                  Show metadata for one secret.
  describe NAME --set "TEXT" [--tenant SLUG] [--stack S]
                                  Update the description. Names are
                                  immutable — rename = generate-new +
                                  revoke-old.
  policy NAME --pull none|reviewed|any [--tenant SLUG] [--stack S]
                                  Say whether work dispatched to a
                                  workspace may be handed this secret
                                  itself. none (the default): never.
                                  reviewed: only where reviewed code runs.
                                  any: anywhere, including where code
                                  nobody has read runs.
  revoke NAME [--tenant SLUG] [--stack S]
                                  Soft-delete (the name is freed for
                                  re-creation; old encrypted versions
                                  stay for audit).

To inspect a value: there is no reveal command. Rotate the secret
(or generate a fresh one); both print the value exactly once.

`)
}

// maxSecretValueBytes bounds a value read for `set` and `rotate`. A PEM
// key is a few hundred bytes to a few KiB; a JSON blob of credentials a
// few more.
const maxSecretValueBytes = 64 << 10

// readSecretValue reads the cleartext for `set` and `rotate`, never from
// the command line:
//
//   - from a pipe or a file (`< FILE`): all of stdin, newlines kept, so a
//     multi-line value (a PEM key, a JSON blob) arrives whole;
//   - at a terminal: one hidden line. A first line that opens a PEM block
//     is read on to its END line, so a pasted key arrives whole and none
//     of it is left for the shell to run (and keep in its history).
//
// Surrounding whitespace is trimmed either way; an empty value, or one
// over maxSecretValueBytes, is refused.
func readSecretValue(name string, stderr io.Writer) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return readSecretStream(os.Stdin)
	}
	fmt.Fprintf(stderr, "value for %s (hidden; one line, or pipe a file in: < FILE): ", name)
	val, err := readSecretLines(func() ([]byte, error) { return term.ReadPassword(fd) })
	fmt.Fprintln(stderr) // the newline the hidden input didn't echo
	return val, err
}

// readSecretStream reads a value from a pipe or a file: all of it, up to
// maxSecretValueBytes.
func readSecretStream(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxSecretValueBytes+1))
	if err != nil {
		return "", fmt.Errorf("read the value from stdin: %w", err)
	}
	if len(b) > maxSecretValueBytes {
		return "", fmt.Errorf("the value on stdin is over %d KiB", maxSecretValueBytes>>10)
	}
	val := strings.TrimSpace(string(b))
	if val == "" {
		return "", errors.New("empty value on stdin")
	}
	return val, nil
}

// readSecretLines reads a value at a terminal, a line at a time from
// readLine: one line, or a whole PEM block when the first line opens one.
func readSecretLines(readLine func() ([]byte, error)) (string, error) {
	first, err := readLine()
	if err != nil {
		return "", fmt.Errorf("read the value: %w", err)
	}
	val := strings.TrimSpace(string(first))
	if val == "" {
		return "", errors.New("empty value")
	}
	if !strings.HasPrefix(val, "-----BEGIN ") || !strings.HasSuffix(val, "-----") {
		return val, nil
	}
	lines := []string{val}
	size := len(val)
	for {
		b, err := readLine()
		if err != nil {
			return "", errors.New("the PEM block ended before its -----END line")
		}
		line := strings.TrimSpace(string(b))
		lines = append(lines, line)
		if size += len(line) + 1; size > maxSecretValueBytes {
			return "", fmt.Errorf("the PEM block is over %d KiB", maxSecretValueBytes>>10)
		}
		if strings.HasPrefix(line, "-----END ") {
			return strings.Join(lines, "\n"), nil
		}
	}
}

func runSecretsSet(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	desc := fs.String("description", "", "operator-visible description")
	yes := fs.Bool("yes", false, "skip the confirmation prompt before modifying a non-local chassis")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets set: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	// Re-parse trailing flags placed after the positional NAME. Go's
	// stdlib flag pkg stops at the first non-flag arg, so `set FOO
	// --tenant default --url ...` would otherwise silently drop the
	// flags. Mirrors the pattern in tenant_cmd.go (e.g. runHostnamesAdd).
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets set: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets set: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets set: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)
	if err := ConfirmTargetStd(resolvedProfile, target.Addr, *yes, false, stderr); err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets set: %v", err)
		return 1
	}

	value, err := readSecretValue(name, stderr)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets set: %v", err)
		return 1
	}

	cli := client.New(target)
	// Try create first; on 409 (exists), rotate.
	created, cerr := cli.CreateSecret(context.Background(), client.CreateSecretRequest{
		Name:        name,
		Value:       value,
		Description: *desc,
		Stack:       *stack,
	})
	if cerr == nil {
		fmt.Fprintf(stdout, "created %s (v%d) in tenant %q\n", created.Name, created.VersionNo, target.Tenant)
		return 0
	}
	// Detect 409 / secret_exists; fall through to rotate.
	if he, ok := cerr.(*client.HTTPError); ok && he.Code == "secret_exists" {
		rotated, rerr := cli.RotateSecret(context.Background(), name, *stack, value)
		if rerr != nil {
			PrintCLIErrorf(stderr, "auth tenant secrets set: rotate: %v", rerr)
			return 1
		}
		fmt.Fprintf(stdout, "rotated %s → v%d in tenant %q\n", rotated.Name, rotated.VersionNo, target.Tenant)
		return 0
	}
	PrintCLIErrorf(stderr, "auth tenant secrets set: %v", cerr)
	return 1
}

func runSecretsGenerate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	desc := fs.String("description", "", "operator-visible description")
	byteLen := fs.Int("byte-len", 32, "number of random bytes to mint")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets generate: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets generate: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets generate: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets generate: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)

	cli := client.New(target)
	res, err := cli.GenerateSecret(context.Background(), client.GenerateSecretRequest{
		Name:        name,
		Description: *desc,
		Stack:       *stack,
		ByteLen:     *byteLen,
	})
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets generate: %v", err)
		return 1
	}
	// Reveal-once: print the value to stdout. Operator captures it
	// here or loses it. The trailing newline is intentional — keeps
	// "copy from terminal" clean across shell selections.
	fmt.Fprintln(stdout, res.Value)
	fmt.Fprintf(stderr, "generated %s (v%d) in tenant %q. The value above is shown ONCE — rotate to see again.\n",
		res.Secret.Name, res.Secret.VersionNo, target.Tenant)
	return 0
}

func runSecretsRotate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets rotate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	generate := fs.Bool("generate", false, "mint a random value instead of prompting (prints once)")
	byteLen := fs.Int("byte-len", 32, "number of random bytes (only with --generate)")
	yes := fs.Bool("yes", false, "skip the confirmation prompt before modifying a non-local chassis")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets rotate: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets rotate: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets rotate: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets rotate: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)
	if err := ConfirmTargetStd(resolvedProfile, target.Addr, *yes, false, stderr); err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets rotate: %v", err)
		return 1
	}
	cli := client.New(target)

	if *generate {
		res, gerr := cli.RotateSecretGenerated(context.Background(), name, *stack, *byteLen)
		if gerr != nil {
			PrintCLIErrorf(stderr, "auth tenant secrets rotate --generate: %v", gerr)
			return 1
		}
		fmt.Fprintln(stdout, res.Value)
		fmt.Fprintf(stderr, "rotated %s → v%d in tenant %q. The value above is shown ONCE.\n",
			res.Secret.Name, res.Secret.VersionNo, target.Tenant)
		return 0
	}

	value, err := readSecretValue(name, stderr)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets rotate: %v", err)
		return 1
	}
	res, err := cli.RotateSecret(context.Background(), name, *stack, value)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets rotate: %v", err)
		return 1
	}
	fmt.Fprintf(stdout, "rotated %s → v%d in tenant %q\n", res.Name, res.VersionNo, target.Tenant)
	return 0
}

func runSecretsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets list: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets list: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets list: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)

	rows, err := client.New(target).ListSecrets(context.Background())
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets list: %v", err)
		return 1
	}
	if len(rows) == 0 {
		fmt.Fprintf(stdout, "(no secrets in tenant %q)\n", target.Tenant)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTACK\tVERSION\tPULL\tCREATED_AT\tLAST_ROTATED\tDESCRIPTION")
	for _, s := range rows {
		fmt.Fprintf(tw, "%s\t%s\tv%d\t%s\t%s\t%s\t%s\n",
			s.Name, dashIfEmpty(s.Stack), s.VersionNo, pullOrNone(s.Pull),
			s.CreatedAt, dashIfEmpty(s.LastRotatedAt), dashIfEmpty(s.Description))
	}
	_ = tw.Flush()
	return 0
}

func runSecretsShow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets show: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets show: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets show: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets show: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)

	s, err := client.New(target).GetSecret(context.Background(), name, *stack)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets show: %v", err)
		return 1
	}
	fmt.Fprintf(stdout, "name:           %s\n", s.Name)
	fmt.Fprintf(stdout, "stack:          %s\n", dashIfEmpty(s.Stack))
	fmt.Fprintf(stdout, "version:        v%d\n", s.VersionNo)
	fmt.Fprintf(stdout, "key_version:    %d\n", s.KeyVersion)
	fmt.Fprintf(stdout, "pull:           %s\n", pullOrNone(s.Pull))
	fmt.Fprintf(stdout, "description:    %s\n", dashIfEmpty(s.Description))
	fmt.Fprintf(stdout, "created_at:     %s\n", s.CreatedAt)
	fmt.Fprintf(stdout, "created_by:     %s\n", dashIfEmpty(s.CreatedBy))
	fmt.Fprintf(stdout, "last_rotated:   %s\n", dashIfEmpty(s.LastRotatedAt))
	fmt.Fprintf(stdout, "secret_id:      %s\n", s.SecretID)
	return 0
}

func runSecretsDescribe(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets describe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	newDesc := fs.String("set", "", "new description text (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets describe: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	// Re-parse trailing flags BEFORE the --set Visit below — otherwise
	// `describe FOO --set "new desc"` silently drops --set.
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}
	// `--set` not provided → reject. Updating description-to-empty is
	// allowed if the operator explicitly passes --set="".
	wasSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "set" {
			wasSet = true
		}
	})
	if !wasSet {
		PrintCLIError(stderr, "auth tenant secrets describe: --set is required")
		return 2
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets describe: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets describe: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets describe: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)

	s, err := client.New(target).UpdateSecretDescription(context.Background(), name, *stack, *newDesc)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets describe: %v", err)
		return 1
	}
	fmt.Fprintf(stdout, "updated %s description: %q\n", s.Name, s.Description)
	return 0
}

// pullOrNone renders a pull policy. A chassis that predates the policy
// sends none, and hands no secret to dispatched work.
func pullOrNone(pull string) string {
	if pull == "" {
		return "none"
	}
	return pull
}

func runSecretsPolicy(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets policy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	pull := fs.String("pull", "", "none | reviewed | any (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets policy: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	// Re-parse trailing flags, so `policy NAME --pull any` sees --pull.
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets policy NAME staging`
		*targetSel = trailingPositional(fs)
	}
	switch *pull {
	case "none", "reviewed", "any":
	case "":
		PrintCLIError(stderr, "auth tenant secrets policy: --pull is required: none, reviewed or any")
		return 2
	default:
		PrintCLIErrorf(stderr, "auth tenant secrets policy: --pull %q: want none, reviewed or any", *pull)
		return 2
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets policy: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets policy: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets policy: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)

	s, err := client.New(target).SetSecretPolicy(context.Background(), name, *stack, *pull)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets policy: %v", err)
		return 1
	}
	fmt.Fprintf(stdout, "%s pull policy: %s\n", s.Name, pullOrNone(s.Pull))
	switch pullOrNone(s.Pull) {
	case "any":
		fmt.Fprintln(stdout, "  A run may now be handed this secret on an unreviewed node too: one where")
		fmt.Fprintln(stdout, "  any program may run. A secret that was handed over cannot be recalled;")
		fmt.Fprintln(stdout, "  only rotating it ends the exposure.")
	case "reviewed":
		fmt.Fprintln(stdout, "  A run may now be handed this secret on a reviewed node: one that runs only")
		fmt.Fprintln(stdout, "  what was reviewed before it was installed. It still needs a run grant that")
		fmt.Fprintln(stdout, "  names the secret, and a principal granted its release.")
	}
	return 0
}

func runSecretsRevoke(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth tenant secrets revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	url := fs.String("url", "", "chassis admin endpoint")
	profile := fs.String("profile", "", "profile name")
	targetSel := fs.String("target", "", "chassis to act on: a profile name or a raw admin URL")
	tenant := fs.String("tenant", "", "tenant slug")
	stack := fs.String("stack", "", "stack scope (empty = tenant-wide)")
	yes := fs.Bool("yes", false, "skip the confirmation prompt before modifying a non-local chassis")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() < 1 {
		PrintCLIError(stderr, "auth tenant secrets revoke: NAME is required")
		return 2
	}
	name := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 2
	}
	if *targetSel == "" { // a trailing positional selects the target, e.g. `secrets set NAME staging`
		*targetSel = trailingPositional(fs)
	}

	applyTargetSelector(*targetSel, url, profile)
	resolvedProfile, err := resolveProfileForTenant(*profile, "")
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets revoke: %v", err)
		return 1
	}
	target, err := buildSignedTarget(resolvedProfile, *url)
	if err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets revoke: %v", err)
		return 1
	}
	if target.Auth == nil && !LocalChassis(target.Addr) {
		PrintCLIError(stderr, "auth tenant secrets revoke: no signing key configured")
		return 1
	}
	target.Tenant = ResolveTenant(*tenant, resolvedProfile)
	if err := ConfirmTargetStd(resolvedProfile, target.Addr, *yes, false, stderr); err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets revoke: %v", err)
		return 1
	}

	if err := client.New(target).RevokeSecret(context.Background(), name, *stack); err != nil {
		PrintCLIErrorf(stderr, "auth tenant secrets revoke: %v", err)
		return 1
	}
	fmt.Fprintf(stdout, "revoked %s from tenant %q (name freed for re-creation)\n", name, target.Tenant)
	return 0
}
