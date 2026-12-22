package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// standInCommand is the hidden brain-eval command that the stand-in CLI of an exclusion case
// runs: `brain-eval stand-in <kind> <input file> <out file> <CLI args>`.
const standInCommand = "stand-in"

// standInVersion is the version of the stand-in CLI: above each min_version of the launch data.
const standInVersion = "999.0.0"

// startEvent is the start event of Claude and Codex.
const startEvent = "SessionStart"

// standInCLI writes a stand-in for the CLI of kind and returns its folder, for the front of the
// PATH. The stand-in writes the brief that `brain <kind>` gives it to the file out; its start
// hook gets the start input in.
func (r *Runner) standInCLI(dir, kind string, in []byte, out string) (bin string, err error) {
	bin = filepath.Join(dir, ".brain-eval-bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", err
	}
	input := out + ".json"
	if err := os.WriteFile(input, in, 0o600); err != nil {
		return "", err
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %s %s %s %s %s \"$@\"\n", shellQuote(r.Self), standInCommand, kind, shellQuote(input), shellQuote(out))
	return bin, os.WriteFile(filepath.Join(bin, kind), []byte(script), 0o700) //nolint:gosec // a CLI must be executable
}

// standIn is the stand-in CLI: it takes the start brief from its args as the real CLI does, and
// writes it to the out file. With no Brain flags, as in a plain start, the brief is empty.
func standIn(args []string, stdout io.Writer) error {
	if len(args) < 3 {
		return errors.New("want <kind> <input file> <out file> <CLI args>")
	}
	kind, input, out, args := args[0], args[1], args[2], args[3:]
	if len(args) == 1 && args[0] == "--version" {
		_, err := fmt.Fprintln(stdout, standInVersion)
		return err
	}
	in, err := os.ReadFile(input)
	if err != nil {
		return err
	}
	var text []byte
	var hooks []string
	switch kind {
	case "claude":
		text, hooks, err = claudeStart(args)
	case "codex":
		hooks, err = codexStart(args)
	default:
		err = fmt.Errorf("no stand-in for %q", kind)
	}
	if err != nil {
		return err
	}
	for _, h := range hooks {
		cmd := exec.Command("sh", "-c", h) // as the CLIs run a hook command
		cmd.Stdin, cmd.Stderr = bytes.NewReader(in), os.Stderr
		printed, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("start hook %q: %w", h, err)
		}
		text = append(text, printed...)
	}
	return os.WriteFile(out, text, 0o600)
}

// hookGroup is one matcher group of a hook event.
type hookGroup struct {
	Hooks []struct {
		Command string `json:"command" toml:"command"`
	} `json:"hooks" toml:"hooks"`
}

func commands(groups []hookGroup) []string {
	var cs []string
	for _, g := range groups {
		for _, h := range g.Hooks {
			cs = append(cs, h.Command)
		}
	}
	return cs
}

// claudeStart returns the text of --append-system-prompt-file and the start hook commands of
// --settings in the Claude args.
func claudeStart(args []string) (text []byte, hooks []string, err error) {
	for _, a := range args {
		name, path, _ := strings.Cut(a, "=")
		switch name {
		case "--append-system-prompt-file":
			if text, err = os.ReadFile(path); err != nil {
				return nil, nil, err
			}
		case "--settings":
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, nil, err
			}
			var s struct {
				Hooks map[string][]hookGroup `json:"hooks"`
			}
			if err := json.Unmarshal(data, &s); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", path, err)
			}
			hooks = commands(s.Hooks[startEvent])
		}
	}
	return text, hooks, nil
}

// codexStart returns the start hook commands of the -c hooks.SessionStart override in the Codex
// args.
func codexStart(args []string) ([]string, error) {
	for i, a := range args {
		if a != "-c" || i+1 == len(args) || !strings.HasPrefix(args[i+1], "hooks."+startEvent+"=") {
			continue
		}
		var c struct {
			Hooks map[string][]hookGroup `toml:"hooks"`
		}
		if _, err := toml.Decode(args[i+1], &c); err != nil {
			return nil, fmt.Errorf("-c %s: %w", args[i+1], err)
		}
		return commands(c.Hooks[startEvent]), nil
	}
	return nil, nil
}
