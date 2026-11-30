package cli

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loremlabs/thanks-computer/chassis/attached/home"
)

// TestHelperHold is not a test: run with TXCO_TEST_HOLD set, it is a stand-in
// for a background `txco attach`. It holds the lock, writes its pid, and on a
// TERM ends the share as txco attach does (the credential removed) and exits.
func TestHelperHold(t *testing.T) {
	lock, cred := os.Getenv("TXCO_TEST_HOLD"), os.Getenv("TXCO_TEST_CRED")
	if lock == "" {
		t.Skip("a helper process, not a test")
	}
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil || syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		os.Exit(3)
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	select {
	case <-term:
	case <-time.After(30 * time.Second):
	}
	_ = os.Remove(cred)
	_ = os.Remove(lock)
	os.Exit(0)
}

const (
	detachA = "atc-000000000000000000000000000000aa"
	detachB = "atc-000000000000000000000000000000bb"
)

func detachRig(t *testing.T) home.Home {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TXCO_HOME", dir)
	h := home.Home{Dir: filepath.Join(dir, "attach")}
	was := isTxco
	isTxco = func(int) bool { return true }
	t.Cleanup(func() { isTxco = was })
	return h
}

// share saves a while-running credential and starts a stand-in holding it.
func share(t *testing.T, h home.Home, id, label string) *exec.Cmd {
	t.Helper()
	if err := h.Save(home.Credential{ID: id, Address: "https://attach.example.com", Label: label, Root: t.TempDir(),
		Seed: make([]byte, ed25519.SeedSize), CreatedAt: time.Now().UTC(), WhileRunning: true}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHold$")
	cmd.Env = append(os.Environ(),
		"TXCO_TEST_HOLD="+filepath.Join(h.CredentialsDir(), id+".lock"),
		"TXCO_TEST_CRED="+filepath.Join(h.CredentialsDir(), id+".json"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	for until := time.Now().Add(10 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if pid, held := h.Holder(id); held && pid == cmd.Process.Pid {
			return cmd
		}
	}
	t.Fatal("the stand-in never held the lock")
	return nil
}

func TestDetach(t *testing.T) {
	h := detachRig(t)
	var out, errb bytes.Buffer
	if code := runDetach(nil, &out, &errb); code != 0 || !strings.Contains(out.String(), "Nothing is shared") {
		t.Fatalf("nothing shared: %d %q %q", code, out.String(), errb.String())
	}
	a := share(t, h, detachA, "the pony sc.test")
	share(t, h, detachB, "the pony other.one")

	out.Reset()
	errb.Reset()
	if code := runDetach(nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "name one, or pass --all") {
		t.Errorf("two shared and none named: %d %q", code, errb.String())
	}
	if code := runDetach([]string{"nope"}, &out, &errb); code != 1 {
		t.Errorf("a name nothing matches: %d", code)
	}

	out.Reset()
	errb.Reset()
	if code := runDetach([]string{"sc.test"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "detached: the pony sc.test in") {
		t.Fatalf("detach by name: %d %q %q", code, out.String(), errb.String())
	}
	if err := a.Wait(); err != nil {
		t.Errorf("the share's process did not end as asked: %v", err)
	}
	if _, ok := h.Get(detachA); ok {
		t.Error("its credential is still there")
	}
	if _, held := h.Holder(detachB); !held {
		t.Error("the other share was stopped too")
	}

	out.Reset()
	if code := runDetach(nil, &out, &errb); code != 0 || !strings.Contains(out.String(), "detached: the pony other.one") {
		t.Errorf("the one left, unnamed: %d %q", code, out.String())
	}
}

// A share held by a process that wrote no pid (an older txco) is not
// signalled: the owner is told to stop it where it runs.
func TestDetachOlder(t *testing.T) {
	h := detachRig(t)
	share(t, h, detachA, "the pony sc.test")
	_ = os.WriteFile(filepath.Join(h.CredentialsDir(), detachA+".lock"), nil, 0o600)
	var out, errb bytes.Buffer
	if code := runDetach(nil, &out, &errb); code != 1 || !strings.Contains(errb.String(), "Ctrl-C") {
		t.Errorf("an older txco's share: %d %q", code, errb.String())
	}
}

func TestAttachLogs(t *testing.T) {
	h := home.Home{Dir: t.TempDir()}
	log := "2026-11-30T16:19:28Z attached: the pony sc.test in ~/site\n" +
		"2026-11-30T16:19:29Z request credential=atc-x id=req_1 detach=false stdin=0 reply=10 ms=9\n" +
		"2026-11-30T16:19:29Z $ npm test · exit 0 · 0.4s\n" +
		"2026-11-30T16:19:30Z   runs: Bash npm test\n"
	if err := os.WriteFile(h.LogPath(), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := runAttachLogs(h, []string{"-n", "2"}, &out, &bytes.Buffer{}); code != 0 {
		t.Fatal(code)
	}
	at := time.Date(2026, 11, 30, 16, 19, 29, 0, time.UTC).Local().Format("Jan 02 15:04:05")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || lines[0] != at+" $ npm test · exit 0 · 0.4s" || !strings.HasSuffix(lines[1], "   runs: Bash npm test") {
		t.Errorf("the last two lines, at local time:\n%s", out.String())
	}
	out.Reset()
	if code := runAttachLogs(home.Home{Dir: t.TempDir()}, nil, &out, &bytes.Buffer{}); code != 0 || !strings.Contains(out.String(), "Nothing yet") {
		t.Errorf("no log yet: %q", out.String())
	}
}
