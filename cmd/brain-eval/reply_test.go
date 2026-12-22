package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A long Claude reply scrolls the ask off its screen. The runner then takes the reply from the
// session file of the Claude that it started. A file of another prompt, or no single file, gives
// no reply, so the result stays UNSURE.
func TestReplyFromClaudeSession(t *testing.T) {
	line := func(kind, id, text string) string {
		content, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"type":%q,"uuid":%q,"timestamp":"2026-09-29T12:00:00.000Z","message":{"id":%q,"role":%q,"content":%s}}`+"\n",
			kind, id, id, kind, content)
	}
	for _, tt := range []struct {
		name  string
		files func(prompt, reply string) map[string]string
		old   bool // the files are older than the start of the CLI
		found bool
	}{
		{"the session", func(prompt, reply string) map[string]string {
			return map[string]string{"a.jsonl": line("user", "u", prompt) + line("assistant", "m", reply)}
		}, false, true},
		{"no reply yet", func(prompt, _ string) map[string]string {
			return map[string]string{"a.jsonl": line("user", "u", prompt)}
		}, false, false},
		{"another prompt", func(_, reply string) map[string]string {
			return map[string]string{"a.jsonl": line("user", "u", "hello") + line("assistant", "m", reply)}
		}, false, false},
		{"two sessions", func(prompt, reply string) map[string]string {
			text := line("user", "u", prompt) + line("assistant", "m", reply)
			return map[string]string{"a.jsonl": text, "b.jsonl": text}
		}, false, false},
		{"an old session", func(prompt, reply string) map[string]string {
			return map[string]string{"a.jsonl": line("user", "u", prompt) + line("assistant", "m", reply)}
		}, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.scrolled = true
			e.fake.answer = func(p *fakePane, prompt string) string {
				dir, err := filepath.EvalSymlinks(p.cwd)
				if err != nil {
					t.Fatal(err)
				}
				folder := filepath.Join(e.home, ".claude", "projects", strings.NewReplacer("/", "-", "_", "-", ".", "-").Replace(dir))
				for name, text := range tt.files(prompt, "The top of the reply.\n"+knows(p, prompt)) {
					file := filepath.Join(folder, name)
					write(t, file, text)
					if tt.old {
						at := time.Now().Add(-time.Hour)
						if err := os.Chtimes(file, at, at); err != nil {
							t.Fatal(err)
						}
					}
				}
				return "the end of the reply"
			}
			if _, err := e.r.Run(context.Background(), deliveryCase("claude")); err != nil {
				t.Fatal(err)
			}
			got := readResults(t, e)[0]
			if found := strings.HasPrefix(got.Reply, "The top of the reply."); found != tt.found || (got.Status == string(Incomplete)) == tt.found {
				t.Errorf("result %s (%s), reply %q; want the reply of the session file: %t", got.Status, got.Why, got.Reply, tt.found)
			}
		})
	}
}

// In a pane of its own test session, herdr can take the arguments of brain-eval for an agent, and
// the reset would run beside it: the run stops with the way out.
func TestRunInOwnSession(t *testing.T) {
	e := newEnv(t)
	own := e.fake.add("w9:p1", t.TempDir())
	e.r.Environ = append(e.r.Environ, "HERDR_SESSION="+session, "HERDR_PANE_ID="+own.pane.ID)
	_, err := e.r.Run(context.Background(), deliveryCase("claude"))
	if err == nil || !strings.Contains(err.Error(), "run it in a shell outside that session") {
		t.Errorf("Run() = %v, want the way out", err)
	}
}
