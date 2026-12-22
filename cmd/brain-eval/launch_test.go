package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aryanVijaywargia/herdr-brain/internal/bindings"
	"github.com/aryanVijaywargia/herdr-brain/internal/herdr"
	"github.com/aryanVijaywargia/herdr-brain/internal/store"
)

// #472: the runner starts Claude and Codex with `brain <kind>`, typed into the shell of a new
// pane, and never with `herdr agent start`, so a run needs no global hook. A CLI that does not
// start stops the run with the reason.
func TestLaunchAgent(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		e := newEnv(t)
		e.fake.answer = knows
		e.hook(t, store.ResultEmitted, "")
		if _, err := e.r.Run(context.Background(), deliveryCase(kind)[:1]); err != nil {
			t.Fatal(err)
		}
		if rs := readResults(t, e); len(rs) != 1 || rs[0].Status != string(Delivered) {
			t.Errorf("%s: results %+v, want one delivered", kind, rs)
		}
		if p := e.fake.panes["w1:p2"]; p == nil || len(p.ran) != 1 || strings.Fields(p.ran[0])[1] != kind {
			t.Errorf("%s: the CLI pane %+v, want one brain %s", kind, p, kind)
		}
	}

	e := newEnv(t)
	e.fake.noAgent = true
	e.r.Timeouts.Start = 20 * time.Millisecond
	_, err := e.r.Run(context.Background(), deliveryCase("claude")[:1])
	if err == nil || !strings.Contains(err.Error(), "brain claude started no ready claude in pane w1:p2") {
		t.Errorf("Run() = %v, want the claude that did not start", err)
	}
}

// lateDialog is a fake herdr whose CLI looks idle in the first reads, and then shows a dialog.
type lateDialog struct {
	*fakeHerdr
	reads int
}

func (l *lateDialog) Agent(ctx context.Context, id string) (a herdr.Agent, err error) {
	if a, err = l.fakeHerdr.Agent(ctx, id); err == nil {
		if l.reads++; l.reads > 3 {
			a.Status = statusBlocked
		}
	}
	return a, err
}

// A CLI that looks idle before it draws its start dialog is not ready.
func TestLaunchAgentLateDialog(t *testing.T) {
	e := newEnv(t)
	e.r.Timeouts.Settle = time.Second
	pane := e.fake.add("w1:p1", t.TempDir())
	err := e.r.launchAgent(context.Background(), &lateDialog{fakeHerdr: e.fake}, "probe", "claude", pane.pane.ID, nil)
	if !hasCode(err, "agent_not_ready") || e.fake.agents["probe"] != "w1:p1" {
		t.Errorf("launchAgent() = %v, agents %v; want agent_not_ready and the name", err, e.fake.agents)
	}
}

// launchFault finds the brain and the CLI on the PATH and checks the CLI version.
func TestLaunchFault(t *testing.T) {
	bin := t.TempDir()
	environ := []string{"PATH=" + bin}
	check := func(want string) {
		t.Helper()
		got := launchFault(context.Background(), environ, "claude")
		if (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("launchFault() = %q, want %q", got, want)
		}
	}
	check("brain is not on PATH")
	cliOnPath(t, bin, "brain", "brain")
	check("not found on PATH")
	cliOnPath(t, bin, "claude", "1.0.0 (Claude Code)")
	check("older than")
	cliOnPath(t, bin, "claude", "999.0.0 (Claude Code)")
	check("")
}

// serveHerdr is a herdr for the real brain: an API socket at e.socket and a CLI that show each
// pane wN:pM in workspace wN, or as gone once the fake herdr closed it.
func serveHerdr(t *testing.T, e *env) (bin string) {
	t.Helper()
	dir := t.TempDir()
	e.fake.closedDir = dir
	ln, err := net.Listen("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var req struct {
				Params struct {
					PaneID string `json:"pane_id"`
				} `json:"params"`
			}
			_ = json.Unmarshal(line, &req) // a request with no pane gets a bad pane
			ws, _, _ := strings.Cut(req.Params.PaneID, ":")
			_, _ = fmt.Fprintf(conn, `{"id":"brain","result":{"type":"pane_info","pane":{"pane_id":%q,"workspace_id":%q,"tab_id":"%s:t1"}}}`+"\n",
				req.Params.PaneID, ws, ws)
			_ = conn.Close()
		}
	}()
	bin = filepath.Join(dir, "herdr")
	write(t, bin, `#!/bin/sh
case "$1 $2" in
"pane get")
	if [ -e `+shellQuote(dir)+`/"$3" ]; then echo '{"error":{"code":"pane_not_found","message":"gone"}}' >&2; exit 1; fi
	ws=${3%%:*}
	echo '{"result":{"type":"pane_info","pane":{"pane_id":"'"$3"'","tab_id":"'"$ws"':t1","workspace_id":"'"$ws"'"}}}' ;;
"workspace list") echo '{"result":{"type":"workspace_list","workspaces":[{"workspace_id":"'"$HERDR_WORKSPACE_ID"'","label":"case","number":1}]}}' ;;
*) exit 1 ;;
esac
`)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// #472, end to end with the real brain binary: each exclusion probe of the repo passes for
// `brain claude` and `brain codex` with no global hook, and the launch gives the global part of
// the brief in a workspace with no map entry.
func TestExclusionRealBrain(t *testing.T) {
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "brain"), "../brain").CombinedOutput(); err != nil {
		t.Fatalf("build brain: %v: %s", err, out)
	}
	e := newEnv(t)
	short, err := os.MkdirTemp("", "be") // a socket path has a limit of about 104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	e.socket = filepath.Join(short, "s")
	e.fake.session = filepath.Join(short, "session.json")
	e.bind(t, bindings.KindTest)
	e.r.Timeouts.Step = time.Minute
	for k, v := range map[string]string{"HOME": e.home, "PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HERDR_ENV": "1", "HERDR_SESSION": session, "HERDR_SOCKET_PATH": e.socket, "HERDR_BIN_PATH": serveHerdr(t, e)} {
		t.Setenv(k, v)
	}
	cases, err := loadProbes("../../evals/probes/exclusion.toml")
	if err != nil {
		t.Fatal(err)
	}
	cases = slices.DeleteFunc(cases, func(c Case) bool { return c.Control })
	for i, c := range cases {
		if c.Hook == "no-herdr-answer" { // it waits 5 s for herdr: one CLI is enough
			cases[i].Probes = c.Probes[:1]
		}
	}
	if _, err := e.r.Run(context.Background(), cases); err != nil {
		t.Fatal(err)
	}
	rs := readResults(t, e)
	if len(rs) != 9 {
		t.Errorf("%d results, want 9", len(rs))
	}
	for _, r := range rs {
		want := NotDelivered
		if r.Case == "exclusion-other-workspace" {
			want = Delivered
		}
		if r.Label != string(Pass) || r.Status != string(want) {
			t.Errorf("%s %s: %s, %s (%s) %s; want PASS, %s", r.Case, r.Harness, r.Status, r.Label, r.Rule, r.Reply, want)
		}
	}
}
