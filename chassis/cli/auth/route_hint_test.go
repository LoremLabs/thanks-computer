package auth

import (
	"bytes"
	"strings"
	"testing"
)

// The record a user copies into DNS names the deployment's own target when
// the chassis sent one, and a placeholder when it did not.
func TestPrintRouteHint(t *testing.T) {
	var with bytes.Buffer
	printRouteHint(&with, "shop.example.com", "custom.example.net")
	if got := with.String(); !strings.Contains(got, "shop.example.com.  CNAME  custom.example.net.") {
		t.Errorf("with a target, want the exact record; got:\n%s", got)
	}
	if strings.Contains(with.String(), "operator") {
		t.Errorf("with a target, the placeholder must not print; got:\n%s", with.String())
	}

	var without bytes.Buffer
	printRouteHint(&without, "shop.example.com", "")
	if got := without.String(); !strings.Contains(got, "CNAME shop.example.com. -> <your operator's custom-domain target>") {
		t.Errorf("without a target, want the placeholder; got:\n%s", got)
	}
}
