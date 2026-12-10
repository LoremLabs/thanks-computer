package auth

import (
	"crypto/ed25519"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/loremlabs/thanks-computer/chassis/cli/banner"
	"github.com/loremlabs/thanks-computer/chassis/oidc"
)

const defaultKeyName = "local"

// runInit generates an ed25519 keypair and writes only the private
// PEM. No network call, no meta file — that's `enroll`'s job. Most
// developers want `bootstrap-local` instead; init is for the case
// where the chassis is reached through some other enrollment path.
func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auth init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	homeHint := HomePathPretty()
	name := fs.String("name", defaultKeyName, fmt.Sprintf("key name under %s/keys/ (without .ed25519 suffix)", homeHint))
	onlyThumbprint := fs.Bool("thumbprint", false, "print only the key's thumbprint, and for a key that already exists print its thumbprint instead of failing")
	fs.Usage = func() {
		banner.PrintLogo(stderr)
		fmt.Fprintf(stderr, `
Usage: txco auth init [--name NAME] [--thumbprint]

Generate a fresh ed25519 keypair under %[1]s/keys/<NAME>.ed25519.
Prints the base64 public key so you can paste it into an enrollment
flow elsewhere, and the key's thumbprint. Refuses to overwrite an
existing key file.

The thumbprint is the key's RFC 7638 JWK thumbprint. A platform that
signs a token for this machine puts it in the token as cnf.jkt, so the
token enrolls this key and no other:

    JKT=$(txco auth init --name bakery --thumbprint)
    # ...the platform returns a token whose cnf.jkt is $JKT...
    txco cloud enroll --id-token-file token --profile bakery

With --thumbprint the command prints the thumbprint alone, and is safe
to run again: an existing key is kept and its thumbprint printed.

Flags:
`, homeHint)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}

	keyPath, err := KeyPath(*name)
	if err != nil {
		fmt.Fprintf(stderr, "auth init: %v\n", err)
		return 1
	}

	// --thumbprint on a key that exists: name it, change nothing.
	if *onlyThumbprint {
		if _, statErr := os.Stat(keyPath); statErr == nil {
			priv, err := LoadPrivateKey(keyPath)
			if err != nil {
				fmt.Fprintf(stderr, "auth init: %s exists but cannot be read as a key: %v\n", keyPath, err)
				return 1
			}
			return printThumbprint(priv.Public().(ed25519.PublicKey), stdout, stderr)
		}
	}

	pub, priv, err := GenerateKey()
	if err != nil {
		fmt.Fprintf(stderr, "auth init: generate: %v\n", err)
		return 1
	}
	if err := SavePrivateKey(keyPath, priv); err != nil {
		fmt.Fprintf(stderr, "auth init: %v\n", err)
		return 1
	}
	if *onlyThumbprint {
		return printThumbprint(pub, stdout, stderr)
	}

	fmt.Fprintf(stdout, "key: %s\n", keyPath)
	fmt.Fprintf(stdout, "public_key_b64: %s\n", PublicKeyB64(pub))
	if jkt, err := oidc.KeyThumbprint(pub); err == nil {
		fmt.Fprintf(stdout, "thumbprint: %s\n", jkt)
	}
	return 0
}

// printThumbprint writes pub's thumbprint alone, for a script to capture.
func printThumbprint(pub ed25519.PublicKey, stdout, stderr io.Writer) int {
	jkt, err := oidc.KeyThumbprint(pub)
	if err != nil {
		fmt.Fprintf(stderr, "auth init: thumbprint: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, jkt)
	return 0
}
