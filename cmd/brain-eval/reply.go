package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aryanVijaywargia/herdr-brain/internal/adapter"
	"github.com/aryanVijaywargia/herdr-brain/internal/transcript"
)

// maxTranscript is the longest session file that the runner reads: a probe is one short session.
const maxTranscript = 16 << 20

// notFolder matches each character that Claude replaces with "-" in the name of the folder that
// holds the session files of a working folder.
var notFolder = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeReply returns the reply to ask from the session file of the Claude that this run started
// in the scratch folder dir at start. The runner needs it when a long reply scrolls the ask off
// the alternate screen. It reads only the session folder of dir. found is false when not exactly
// one session since start ends with ask and a reply to it.
func (r *Runner) claudeReply(ctx context.Context, dir, ask string, start time.Time) (text string, found bool, err error) {
	realDir, err := filepath.EvalSymlinks(dir) // Claude uses the real folder
	if err != nil {
		return "", false, err
	}
	home := lookup(r.Environ, "CLAUDE_CONFIG_DIR")
	if home == "" {
		home = filepath.Join(lookup(r.Environ, "HOME"), ".claude")
	}
	folder := filepath.Join(home, "projects", notFolder.ReplaceAllString(realDir, "-"))
	// Claude can write the end of a turn a moment after herdr shows it idle.
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case <-time.After(r.Timeouts.Settle):
	}
	start = start.Truncate(time.Second) // a file time can be coarser than the clock
	files, err := filepath.Glob(filepath.Join(folder, "*.jsonl"))
	if err != nil {
		return "", false, err
	}
	var replies []string
	for _, f := range files {
		if fi, err := os.Stat(f); err != nil || fi.ModTime().Before(start) {
			continue // a session that the runner closed at its trust dialog
		}
		s, err := transcript.ReadClaude(ctx, f, maxTranscript)
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		if err != nil || len(s.Turns) == 0 {
			continue // a file that the runner cannot read shows no reply: the result stays UNSURE
		}
		last := s.Turns[len(s.Turns)-1]
		if reply := strings.TrimSpace(last.Reply.Text); reply != "" &&
			slices.Equal(strings.Fields(last.Prompt.Text), strings.Fields(ask)) {
			replies = append(replies, reply)
		}
	}
	if len(replies) != 1 {
		return "", false, nil
	}
	return replies[0], true, nil
}

// replyText returns the reply to ask in the read screen of a CLI of profile prof, which this run
// started in dir at start: the text after the ask, or for Claude the reply in its session file
// when the screen no longer shows the ask. When found is false, text is what the runner saw, for
// your review of the UNSURE.
func (r *Runner) replyText(ctx context.Context, prof *adapter.Profile, screen, ask, dir string, start time.Time) (text string, found bool, err error) {
	if text, found = replyAfter(screen, ask); found {
		return text, true, nil
	}
	if prof.Kind == transcript.Claude {
		if text, found, err = r.claudeReply(ctx, dir, ask, start); found || err != nil {
			return text, found, err
		}
	}
	return strings.TrimSpace(screen), false, nil
}
