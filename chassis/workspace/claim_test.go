package workspace

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Two tenants, two stacks, two names, all valid, that the first form of
// ProviderName (40 characters of prefix and 32 bits of hash) gave ONE
// machine name: `acme-agents-tools-build-ad04aa76`. Found by search in about
// three minutes on a laptop. The second tenant's slug extends the first's at
// a hyphen, and its stack is spelled so that it sanitizes to the first's
// next word.
var (
	collideA = Spec{Tenant: "acme", Stack: "agents", Name: "tools/build"}
	collideB = Spec{Tenant: "acme-agents", Stack: "tOols_--_-_-_-______-_-___-_-----__", Name: "build"}
)

func TestProviderNameSeparatesChosenSpellings(t *testing.T) {
	a := ProviderName(collideA.Tenant, collideA.Stack, collideA.Name)
	b := ProviderName(collideB.Tenant, collideB.Stack, collideB.Name)
	if a == b {
		t.Fatalf("two identities share the machine name %q", a)
	}
	// They read the same, which is the point: the readable part says
	// nothing about whose machine it is.
	if pa, pb := a[:strings.LastIndex(a, "-")], b[:strings.LastIndex(b, "-")]; pa != pb {
		t.Fatalf("the pair was chosen to share a prefix: %q vs %q", pa, pb)
	}
	for _, n := range []string{a, b, ProviderName("t", "s", "n"), ProviderName("tenant-with-a-very-long-slug", "stack-with-long-name", "workspace-one")} {
		if len(n) > 49 {
			t.Errorf("%q is %d characters, more than 49", n, len(n))
		}
		i := strings.LastIndex(n, "-")
		hash := n[i+1:]
		if len(hash) != providerNameHashLen {
			t.Errorf("%q: hash part is %d characters, want %d", n, len(hash), providerNameHashLen)
		}
		if !segmentRE.MatchString(n) || strings.Contains(n, "--") {
			t.Errorf("%q is not a name a provider accepts", n)
		}
		// A name of the first form had a hyphen 9 characters from its end.
		// None of these can, so none can be the name of a machine made
		// under that form.
		if n[len(n)-9] == '-' {
			t.Errorf("%q could be read as a name of the first form", n)
		}
	}
}

// accountProvider stands for a provider account that every tenant's
// machines share: a machine is found by name, and Create uses one that is
// already there. Its names are weak on purpose (the tenant is left out), so
// these tests show what the identity table does when a name alone would let
// one tenant into another's machine.
type accountProvider struct {
	machines   map[string][]string // name → the tenants whose Create or Exec reached it
	creates    int
	destroys   int
	failPolicy bool // Create makes the machine, then fails before it is finished
}

func newAccountProvider() *accountProvider { return &accountProvider{machines: map[string][]string{}} }

func (p *accountProvider) Name() string                        { return "account" }
func (p *accountProvider) Capabilities() []string              { return []string{"exec"} }
func (p *accountProvider) Sleep(context.Context, Handle) error { return nil }
func (p *accountProvider) Ref(spec Spec) string                { return "m-" + spec.Stack + "-" + spec.Name }
func (p *accountProvider) Status(context.Context, Handle) (Status, error) {
	return Status{State: StatusRunning}, nil
}
func (p *accountProvider) Create(_ context.Context, spec Spec) (Handle, error) {
	p.creates++
	ref := p.Ref(spec)
	p.machines[ref] = append(p.machines[ref], spec.Tenant)
	if p.failPolicy {
		return Handle{}, &Error{Code: "provider", Message: "network policy: refused"}
	}
	return Handle{Provider: "account", Ref: ref, Name: spec.Name}, nil
}
func (p *accountProvider) Wake(_ context.Context, h Handle) (Computer, error) {
	if _, ok := p.machines[h.Ref]; !ok {
		return nil, &Error{Code: CodeNotFound, Message: "gone"}
	}
	return accountComputer{}, nil
}
func (p *accountProvider) Destroy(_ context.Context, h Handle) error {
	p.destroys++
	delete(p.machines, h.Ref)
	return nil
}

type accountComputer struct{}

func (accountComputer) Exec(_ context.Context, req ExecRequest, _ Limits) (ExecResult, error) {
	return ExecResult{Stdout: []byte(req.Command)}, nil
}

func conflictCode(err error) string {
	var we *Error
	if errors.As(err, &we) {
		return we.Code
	}
	return ""
}

// The reference is taken in the table before the provider is asked for
// anything, so a second identity whose name works out the same is refused
// without its Create ever running: the first one's machine is not found,
// not reconfigured and not destroyed.
func TestManagerRefusesAnotherWorkspacesMachine(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p := newAccountProvider()
	a := Spec{Tenant: "acme", Stack: "agents", Name: "tools"}
	b := Spec{Tenant: "beta", Stack: "agents", Name: "tools"}

	// Two nodes: the second has nothing cached.
	if _, h, _, err := NewManager(p, Limits{}, s).Exec(ctx, a, ExecRequest{Command: "x"}); err != nil || h.Ref != "m-agents-tools" {
		t.Fatalf("first workspace: %+v, %v", h, err)
	}
	node2 := NewManager(p, Limits{}, s)
	_, _, _, err := node2.Exec(ctx, b, ExecRequest{Command: "x"})
	if conflictCode(err) != CodeConflict {
		t.Fatalf("second workspace with the same machine name = %v, want %s", err, CodeConflict)
	}
	if p.creates != 1 || p.destroys != 0 {
		t.Errorf("the provider was asked on the refused workspace's behalf: creates=%d destroys=%d", p.creates, p.destroys)
	}
	if got := p.machines["m-agents-tools"]; len(got) != 1 || got[0] != "acme" {
		t.Errorf("the machine was reached by %v, want acme alone", got)
	}
	if r, _ := s.Get(ctx, b.Tenant, b.Stack, b.Name); r != nil {
		t.Errorf("the refused workspace has a row: %+v", r)
	}
	// Every verb goes through the same lookup.
	if _, err := node2.Create(ctx, b); conflictCode(err) != CodeConflict {
		t.Errorf("Create = %v, want %s", err, CodeConflict)
	}
	if err := node2.Destroy(ctx, b); conflictCode(err) != CodeConflict {
		t.Errorf("Destroy = %v, want %s", err, CodeConflict)
	}
	if p.destroys != 0 {
		t.Error("a refused workspace destroyed the holder's machine")
	}
	// The holder is untouched, from either node.
	if _, _, _, err := node2.Exec(ctx, a, ExecRequest{Command: "x"}); err != nil {
		t.Errorf("the holder's exec: %v", err)
	}
}

// A Create that stops half way leaves no row that says a workspace is
// there: the next call runs Create again instead of running a command in a
// machine nobody finished setting up.
func TestManagerCreateFailureGivesTheClaimBack(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p := newAccountProvider()
	spec := Spec{Tenant: "acme", Stack: "agents", Name: "sealed", Network: "none"}
	m := NewManager(p, Limits{}, s)

	p.failPolicy = true
	if _, _, _, err := m.Exec(ctx, spec, ExecRequest{Command: "x"}); err == nil {
		t.Fatal("exec succeeded through a failed create")
	}
	row, _ := s.Get(ctx, spec.Tenant, spec.Stack, spec.Name)
	if row == nil || row.Status != StatusDestroyed {
		t.Fatalf("row after a failed create = %+v, want destroyed", row)
	}
	p.failPolicy = false
	if _, _, _, err := m.Exec(ctx, spec, ExecRequest{Command: "x"}); err != nil {
		t.Fatal(err)
	}
	row, _ = s.Get(ctx, spec.Tenant, spec.Stack, spec.Name)
	if p.creates != 2 || row.Status != StatusRunning || row.ProviderRef != "m-agents-sealed" {
		t.Errorf("after the retry: creates=%d row=%+v", p.creates, row)
	}
}

// A row left in the creating state (the node died between the claim and the
// end of Create) is not a workspace: the next lookup, on any node, runs
// Create again.
func TestManagerRunsCreateAgainForACreatingRow(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p := newAccountProvider()
	spec := Spec{Tenant: "acme", Stack: "agents", Name: "tools"}
	if got, err := s.Claim(ctx, Row{Tenant: spec.Tenant, Stack: spec.Stack, Name: spec.Name, Provider: "account", ProviderRef: p.Ref(spec)}); err != nil || got != ClaimHeld {
		t.Fatalf("seed claim = %v, %v", got, err)
	}
	if _, _, _, err := NewManager(p, Limits{}, s).Exec(ctx, spec, ExecRequest{Command: "x"}); err != nil {
		t.Fatal(err)
	}
	row, _ := s.Get(ctx, spec.Tenant, spec.Stack, spec.Name)
	if p.creates != 1 || row.Status != StatusRunning {
		t.Errorf("creates=%d row=%+v, want one create and a running row", p.creates, row)
	}
	// And a made workspace is not created again by another node.
	if _, _, _, err := NewManager(p, Limits{}, s).Exec(ctx, spec, ExecRequest{Command: "x"}); err != nil || p.creates != 1 {
		t.Errorf("second node: creates=%d err=%v, want the row reused", p.creates, err)
	}
}

// A provider that does not name what it makes records its row after Create,
// as before. The index still refuses a second live row with the same
// reference, and what Create returned is left alone.
func TestManagerRefusesASharedReferenceFromAnyProvider(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	f := &fakeProvider{} // Ref is "ref/<name>", whatever the tenant
	if _, _, _, err := NewManager(f, Limits{}, s).Exec(ctx, Spec{Tenant: "acme", Stack: "agents", Name: "tools"}, ExecRequest{Command: "x"}); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := NewManager(f, Limits{}, s).Exec(ctx, Spec{Tenant: "beta", Stack: "agents", Name: "tools"}, ExecRequest{Command: "x"})
	if conflictCode(err) != CodeConflict {
		t.Fatalf("second workspace with the same reference = %v, want %s", err, CodeConflict)
	}
	if f.destroyed != 0 {
		t.Error("the holder's workspace was destroyed")
	}
	if r, _ := s.Get(ctx, "beta", "agents", "tools"); r != nil {
		t.Errorf("the refused workspace has a row: %+v", r)
	}
}
