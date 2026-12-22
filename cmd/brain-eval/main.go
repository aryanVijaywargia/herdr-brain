// Command brain-eval is the eval runner of Brain (E10). It is a separate tool, not
// a brain command, and scripts/build.sh does not build it. It runs eval cases in the
// brain-eval test herdr session against the test store, and never touches the real store,
// a real pane, the CLI config files or the install record.
//
// E10-S1 gave the runner frame and its isolation rules, E10-S2 the probe files, the labels and
// the results file, E10-S3 the M1 stages, the score, the report and conformance.json, and
// E16-S5 the skill choice stage. The cases come from --probes, or one ad-hoc case from the
// other flags, for a hand test.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aryanVijaywargia/herdr-brain/internal/adapter"
	"github.com/aryanVijaywargia/herdr-brain/internal/herdr"
	"github.com/aryanVijaywargia/herdr-brain/internal/launch"
	"github.com/aryanVijaywargia/herdr-brain/internal/paths"
	"github.com/aryanVijaywargia/herdr-brain/internal/store"
)

const usage = `usage: brain-eval --probes <file or folder> [--stage <stage>]... [--harness <cli>]...
       brain-eval [--step <shell command>]... [--probe <cli>]... [--prompt <text>]

With --probes, runs each probe of the probe file, or of each *.toml file of the folder, and
its control; --stage and --harness keep only the probes of those stages and CLIs. A CLI is
the kind of a Brain profile, for example claude or codex. The stages
are delivery, exclusion, transfer, update, restraint, forget, usefulness, skill-choice and
regression. A
skill-choice case asks one prompt with all fixture skills of its file in the brief, and gets
one result for each skill. It writes the
results to eval-results.json and a short report to eval-report.md in the test store folder. A
run of the delivery stage writes the conformance record of each CLI to conformance.json in
the data home: pending at the start, then pass, fail or inconclusive when the run completes.

A regression case (bug-<issue>) runs the Go tests of one bug's fixture with go test in the
current folder, which must be the root of the Brain repo, and prints one pass or fail line.
The stage ends with one summary line, such as "regression: 24 of 24 pass". It needs no herdr, no CLI and no setup, and --harness leaves it out.

Else runs one ad-hoc case in the brain-eval test session: each --step in a shell pane of a fresh
scratch git folder, then --prompt to a fresh CLI of each --probe. "{{marker}}" in a step or the
prompt is the fresh marker of the case. With no step and no probe, it only runs the checks.
Claude and Codex start with brain claude and brain codex, so brain must be on PATH, and no global
Brain hook of them may be left. Set up first: brain setup, and brain setup --session brain-eval --test <folder>.
Run brain-eval in a shell outside the brain-eval session. It empties the test store folder before each
case, except eval-results.json and eval-report.md, so keep no other file there.
`

// repeated is a flag that can be given more than once.
type repeated []string

func (r *repeated) String() string     { return fmt.Sprint(*r) }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	os.Exit(run(os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func run(args, environ []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == standInCommand { // hidden: only an exclusion case runs it
		if err := standIn(args[1:], stdout); err != nil {
			fmt.Fprintf(stderr, "brain-eval %s: %v\n", standInCommand, err)
			return 1
		}
		return 0
	}
	cases, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "brain-eval: %v\n\n%s", err, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := 0
	if bugs := slices.DeleteFunc(slices.Clone(cases), func(c Case) bool { return c.Stage != regressionStage }); len(bugs) > 0 {
		if runRegression(ctx, ".", environ, bugs, stdout) {
			code = 1
		}
		if cases = slices.DeleteFunc(cases, func(c Case) bool { return c.Stage == regressionStage }); len(cases) == 0 {
			return code
		}
	}
	r, err := newRunner(environ, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "brain-eval: %v\n", err)
		return 1
	}
	out, err := r.Run(ctx, cases)
	for _, o := range out {
		fmt.Fprintf(stdout, "case %s: marker %s\n", o.CaseID, o.Marker)
		for _, rep := range o.Replies {
			fmt.Fprintf(stdout, "--- %s\n%s\n", rep.Harness, rep.Text)
		}
	}
	for _, res := range results(cases, out, nil) { // the line shows no CLI version
		fmt.Fprintln(stdout, resultLine(res))
	}
	if err != nil {
		fmt.Fprintf(stderr, "brain-eval: %v\n", err)
		return 1
	}
	return code
}

func parse(args []string) ([]Case, error) {
	flags := flag.NewFlagSet("brain-eval", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var steps, probes repeated
	flags.Var(&steps, "step", "")
	flags.Var(&probes, "probe", "")
	prompt := flags.String("prompt", "", "")
	probeFiles := flags.String("probes", "", "")
	var onlyStages, onlyHarnesses repeated
	flags.Var(&onlyStages, "stage", "")
	flags.Var(&onlyHarnesses, "harness", "")
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if flags.NArg() != 0 {
		return nil, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *probeFiles != "" {
		if len(steps) > 0 || len(probes) > 0 || *prompt != "" {
			return nil, errors.New("--probes goes only with --stage and --harness")
		}
		cases, err := loadProbes(*probeFiles)
		if err != nil {
			return nil, err
		}
		return only(cases, onlyStages, onlyHarnesses)
	}
	if len(onlyStages) > 0 || len(onlyHarnesses) > 0 {
		return nil, errors.New("--stage and --harness go with --probes")
	}
	if (len(probes) == 0) != (*prompt == "") {
		return nil, errors.New("--probe and --prompt go together")
	}
	if len(steps) == 0 && len(probes) == 0 {
		return nil, nil
	}
	c := Case{ID: "adhoc", Setup: steps}
	kinds := adapter.Kinds(nil)
	for _, p := range probes {
		if !slices.Contains(kinds, p) {
			return nil, fmt.Errorf("--probe %q: want %s", p, oneOf(kinds))
		}
		c.Probes = append(c.Probes, Probe{Harness: p, Prompt: *prompt})
	}
	return []Case{c}, nil
}

// only keeps the cases of stages and the probes of harnesses; an empty list keeps all. A
// harness leaves out the regression cases.
func only(cases []Case, wantStages, wantHarnesses []string) ([]Case, error) {
	for _, s := range wantStages {
		if !slices.Contains(stages, s) {
			return nil, fmt.Errorf("--stage %q: want one of %s", s, strings.Join(stages, ", "))
		}
	}
	kinds := adapter.Kinds(nil)
	for _, h := range wantHarnesses {
		if !slices.Contains(kinds, h) {
			return nil, fmt.Errorf("--harness %q: want %s", h, oneOf(kinds))
		}
	}
	var out []Case
	for _, c := range cases {
		if len(wantStages) > 0 && !slices.Contains(wantStages, c.Stage) {
			continue
		}
		if c.Stage == regressionStage {
			if len(wantHarnesses) == 0 { // a regression case asks no CLI
				out = append(out, c)
			}
			continue
		}
		if len(wantHarnesses) > 0 {
			c.Probes = slices.DeleteFunc(slices.Clone(c.Probes), func(p Probe) bool { return !slices.Contains(wantHarnesses, p.Harness) })
		}
		if len(c.Probes) > 0 {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no probe matches --stage and --harness")
	}
	return out, nil
}

// resultLine is the one-line form of a result: the case, the CLI, the status and the label.
func resultLine(res store.EvalResult) string {
	id := res.Case
	if res.Control {
		id += " (control)"
	}
	line := fmt.Sprintf("%s %s: %s", id, res.Harness, res.Status)
	if res.Label != "" {
		line += fmt.Sprintf(", %s (%s)", res.Label, res.Rule)
	}
	if res.ControlPass {
		line += ", control_pass"
	}
	if res.Why != "" {
		line += "; " + res.Why
	}
	return line
}

// newRunner returns the Runner of a real run with the process environment environ.
func newRunner(environ []string, stdout io.Writer) (*Runner, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r := &Runner{
		Self:    self,
		Launch:  func(ctx context.Context, kind string) string { return launchFault(ctx, environ, kind) },
		Environ: environ,
		Herdr: func(t herdr.Target) (Herdr, error) {
			c, err := newClient(environ, t)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
		// Codex gets the folder trust of the scratch folders on its command line (its profile's
		// eval.args); the runner makes them itself, only in /tmp (E10-S3).
		Scratch:  "/tmp",
		Sessions: func(ctx context.Context) ([]herdr.Session, error) { return herdr.Sessions(ctx, environ) },
		StartServer: func(ctx context.Context, name string) (Server, error) {
			s, err := herdr.StartServer(ctx, environ, name)
			if err != nil {
				return nil, err
			}
			return s, nil
		},
		Alive:    alive,
		Timeouts: defaultTimeouts,
		Now:      time.Now,
		Version: func(ctx context.Context, harness string) (string, error) {
			return cliVersion(ctx, environ, harness)
		},
		Stdout: stdout,
	}
	for _, f := range []struct {
		dst *string
		fn  func() (string, error)
	}{{&r.Bindings, paths.BindingsFile}, {&r.Install, paths.InstallFile}, {&r.MainStore, paths.MainStore}, {&r.Lock, paths.EvalLock},
		{&r.Conformance, paths.ConformanceFile}} {
		p, err := f.fn()
		if err != nil {
			return nil, err
		}
		*f.dst = p
	}
	return r, nil
}

// launchFault returns why the `brain <kind>` on the PATH of environ cannot start the CLI of kind
// with Brain flags, or "".
func launchFault(ctx context.Context, environ []string, kind string) string {
	brain, err := onPath(environ, "brain")
	if err != nil {
		return err.Error()
	}
	c, err := launch.CheckCLI(ctx, environ, kind, brain)
	if err != nil {
		return fmt.Sprintf("brain %s cannot start %s: %v", kind, kind, err)
	}
	if c.Plain != "" {
		return fmt.Sprintf("brain %s starts the plain %s: %s", kind, kind, c.Plain)
	}
	return ""
}

// alive reports whether process pid still runs. EPERM means that it runs as another user.
func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
