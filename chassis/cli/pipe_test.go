package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/cli/bundle"
)

func TestOnlyStack(t *testing.T) {
	ws := &localWorkspace{
		Dir: "/w",
		Ops: []bundle.Op{
			{Stack: "_room", Scope: 100, Name: "echo"},
			{Stack: "app", Scope: 100, Name: "home"},
			{Stack: "_room", Scope: 200, Name: "reply"},
		},
		Bindings: map[string]stackBinding{"app": {}},
		Broken:   map[string]error{"app": os.ErrNotExist},
	}
	got := onlyStack(ws, "_room")
	var names []string
	for _, op := range got.Ops {
		names = append(names, op.Stack+"/"+op.Name)
	}
	if want := []string{"_room/echo", "_room/reply"}; !slices.Equal(names, want) {
		t.Errorf("ops %v, want %v", names, want)
	}
	if len(got.Bindings) != 0 || len(got.Broken) != 0 {
		t.Errorf("kept another stack's binding or breakage: %v %v", got.Bindings, got.Broken)
	}
	if got.Dir != "/w" {
		t.Errorf("dir %q", got.Dir)
	}
}

func TestChassisEnvPersonalities(t *testing.T) {
	ws := t.TempDir()
	devDir := filepath.Join(ws, ".txco", "pipe")
	_, heads := chassisEnv(chassisOpts{Workspace: ws, Personalities: []string{"admin"}}, devAddrs, devDir, "", noParentEnv)
	if !slices.Equal(heads, []string{"admin"}) {
		t.Errorf("heads %v, want admin alone", heads)
	}
	_, heads = chassisEnv(chassisOpts{Workspace: ws}, devAddrs, devDir, "", noParentEnv)
	if !slices.Contains(heads, "web") || !slices.Contains(heads, "cron") {
		t.Errorf("heads %v, want the base ones without Personalities", heads)
	}
}

func TestWaitReload(t *testing.T) {
	log := filepath.Join(t.TempDir(), "chassis.log")
	if err := os.WriteFile(log, []byte("boot\n"+reloadDone+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := reloads(log)
	if before != 1 {
		t.Fatalf("reloads %d, want 1", before)
	}
	go func() {
		time.Sleep(reloadQuiet + 100*time.Millisecond)
		f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(reloadDone + "\n")
		f.Close()
	}()
	start := time.Now()
	waitReload(context.Background(), log, before)
	if took := time.Since(start); took < reloadQuiet || took >= reloadWaitMax {
		t.Errorf("waited %v, want the reload's line, between %v and %v", took, reloadQuiet, reloadWaitMax)
	}
}
