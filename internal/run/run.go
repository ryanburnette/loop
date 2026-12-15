// Package run is the iteration loop.
//
// Custom loop.sh mode is deferred; manifest + one-shot flags only in v1.
package run

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ryanburnette/loop/internal/config"
	"github.com/ryanburnette/loop/internal/control"
	"github.com/ryanburnette/loop/internal/freeze"
	"github.com/ryanburnette/loop/internal/gitinfo"
	"github.com/ryanburnette/loop/internal/manifest"
	"github.com/ryanburnette/loop/internal/mend"
	"github.com/ryanburnette/loop/internal/pi"
	"github.com/ryanburnette/loop/internal/scorecard"
	"github.com/ryanburnette/loop/internal/session"
	"github.com/ryanburnette/loop/internal/ui"
)

// Options is the entry configuration for a run.
type Options struct {
	Dir      string
	Workroot string // override the workroot (used by one-shot, whose dir is in temp)
	OneShot  bool   // true when Dir is a throwaway scratch recipe directory (print absolute state path, keep it)
	Pi       string
	Quiet    bool
	Verbose  bool
	JSON     bool
	Color    *bool
	Compact  string
	MaxIter  int
	Session  string
	ResumeID string
	Out      io.Writer
	Err      io.Writer

	// Flag overrides built into the config overlay instead of mutating process
	// env. Pointer types distinguish "unset" from an explicit zero value so a
	// --branch=false can override LOOP_BRANCH=1 from loop.env.
	Branch     *bool
	BranchBase string
	Approve    *bool
	Context    string
	Models     map[string]string
}

// Run executes a loop and returns a process exit code.
func Run(opts Options) (int, error) {
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.Err
	if errOut == nil {
		errOut = os.Stderr
	}

	loopDir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return 2, err
	}
	if st, err := os.Stat(loopDir); err != nil || !st.IsDir() {
		return 2, fmt.Errorf(".loop directory %s: %w", opts.Dir, err)
	}

	var workroot string
	if opts.Workroot != "" {
		workroot = opts.Workroot
	} else {
		w, err := gitWorkroot(loopDir)
		if err != nil {
			return 2, err
		}
		workroot = w
	}

	overlay := config.Overlay{}
	if opts.MaxIter > 0 {
		n := opts.MaxIter
		overlay.MaxIter = &n
	}
	if opts.Session != "" {
		s := config.SessionMode(opts.Session)
		overlay.Session = &s
	}
	if opts.Compact != "" {
		c := config.CompactMode(opts.Compact)
		overlay.Compact = &c
	}
	if opts.Pi != "" {
		p := opts.Pi
		overlay.PiPath = &p
	}
	if opts.Branch != nil {
		b := *opts.Branch
		overlay.Branch = &b
	}
	if opts.BranchBase != "" {
		b := opts.BranchBase
		overlay.BranchBase = &b
	}
	if opts.Approve != nil {
		a := *opts.Approve
		overlay.Approve = &a
	}
	if opts.Context != "" {
		c := opts.Context
		overlay.Context = &c
	}
	if len(opts.Models) > 0 {
		overlay.Models = opts.Models
	}

	cfg, err := config.Load(loopDir, overlay)
	if err != nil {
		return 2, err
	}

	man, err := manifest.Load(loopDir)
	if err != nil {
		// Custom loop.sh deferred.
		if _, e2 := os.Stat(filepath.Join(loopDir, "loop.sh")); e2 == nil {
			return 2, fmt.Errorf("custom loop.sh mode is deferred")
		}
		return 2, fmt.Errorf("manifest: %w", err)
	}

	runStart := time.Now()

	// Collect git info for display before any branch setup, so GitBranch
	// reflects the branch we started on, not the loop branch we may create.
	gitInfo := gitinfo.Collect(workroot)

	color := false
	if opts.Color != nil {
		color = *opts.Color
	} else if fileIsTTY(out) && os.Getenv("NO_COLOR") == "" {
		color = true
	}
	r := ui.New(ui.Options{Out: out, Err: errOut, Color: color, Quiet: opts.Quiet, Verbose: opts.Verbose, JSON: opts.JSON})

	var (
		id            string
		stateDir      string
		startIter     int
		freezeBase    freeze.Baseline
		resumedLedger mend.Ledger
		resumedMend   []byte
		startSHA      string
	)
	if opts.ResumeID != "" {
		id = opts.ResumeID
		stateDir = filepath.Join(loopDir, "state", id)
		if st, err := os.Stat(stateDir); err != nil || !st.IsDir() {
			return 2, fmt.Errorf("resume state not found: %s", stateDir)
		}
		// A pre-mend handoff is not a mend. Do not rebuild the ledger from it.
		mb, rerr := os.ReadFile(filepath.Join(stateDir, "mend.md"))
		if rerr != nil || len(bytes.TrimSpace(mb)) == 0 {
			return 2, fmt.Errorf("state is missing mend.md; start a new run")
		}
		led, rerr := mend.LoadLedger(filepath.Join(stateDir, "ledger.json"))
		if rerr != nil {
			return 2, fmt.Errorf("state is missing ledger.json; start a new run")
		}
		resumedLedger = led
		resumedMend = mb
		// One read. Later renders use this sha, not a meta.env a turn can edit.
		startSHA = metaValue(stateDir, "START")
		startIter = readIntFile(filepath.Join(stateDir, "iteration"))
		// Point CURRENT_ID at the run being resumed, so `loop status` reports
		// this run and not whichever one happened to start most recently.
		_ = os.WriteFile(filepath.Join(loopDir, "state", "CURRENT_ID"), []byte(id+"\n"), 0o644)
		// Load the original snapshot. Do not call Snapshot: resume must not
		// bless files edited after the run started.
		loaded, err := freeze.Load(filepath.Join(stateDir, "frozen"))
		if err != nil {
			return 2, err
		}
		freezeBase = loaded
	} else {
		id = newID()
		stateDir = filepath.Join(loopDir, "state", id)
		// Branch setup must run before any state files land in the workroot,
		// otherwise the dirty-tree check sees our own writes.
		if cfg.Branch {
			if err := setupBranch(workroot, cfg.BranchBase, id, loopDir); err != nil {
				return 2, err
			}
		}
		if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
			return 2, err
		}
		// After branch setup, or immediately when no branch is created.
		// Resume does not reach here, so it does not rewrite START.
		startSHA = gitHEAD(workroot)
		if err := writeMeta(stateDir, id, cfg, workroot, startSHA); err != nil {
			return 2, err
		}
		if err := os.WriteFile(filepath.Join(stateDir, "gate-log.md"), []byte("# gate log\n"), 0o644); err != nil {
			return 2, err
		}
		if err := os.WriteFile(filepath.Join(stateDir, "iteration"), []byte("0\n"), 0o644); err != nil {
			return 2, err
		}
		if err := os.MkdirAll(filepath.Join(loopDir, "state"), 0o755); err != nil {
			return 2, err
		}
		_ = os.WriteFile(filepath.Join(loopDir, "state", "CURRENT_ID"), []byte(id+"\n"), 0o644)

		// Freeze only on fresh start, never on resume.
		frozenDir := filepath.Join(stateDir, "frozen")
		if err := freeze.Snapshot(workroot, frozenDir, cfg.Freeze); err != nil {
			return 2, err
		}
		// Hold the sums in memory. loop:frozen compares to this copy, not to
		// the files under frozen/, which the turn can edit.
		loaded, err := freeze.Load(frozenDir)
		if err != nil {
			return 2, err
		}
		freezeBase = loaded
		startIter = 0
	}

	branchName := ""
	if cfg.Branch {
		branchName = "loop/" + id
		if b, err := gitCurrentBranch(workroot); err == nil && b != "" {
			branchName = b
		}
	}

	// stateDisplay is what the final result line prints as the run's state
	// location. For a normal loop it is relative to the .loop directory (state/<id>);
	// for a one-shot run the recipe directory is a throwaway temp dir, so the relative
	// path is useless and we print the absolute state dir instead.
	stateDisplay := relState(loopDir, stateDir)
	if opts.OneShot {
		stateDisplay = stateDir
	}

	objective := man.HasObjective()

	// SIGINT / SIGTERM is a control stop: finish the current cheap step if
	// we can, write SUCCESS=0, and exit 1. Do not hang in the pause poll.
	stopSig := make(chan os.Signal, 1)
	signal.Notify(stopSig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stopSig)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// stopped is written by the signal goroutine and read by the step loop, so
	// it has to be atomic — a plain bool here is a data race.
	var stopped atomic.Bool
	go func() {
		select {
		case <-stopSig:
			stopped.Store(true)
			cancel()
		case <-ctx.Done():
			// Run returned; nothing left to stop.
		}
	}()

	r.Header(ui.Header{
		ID:        id,
		Dir:       loopDir,
		WorkRoot:  workroot,
		Branch:    branchName,
		GitRepo:   gitInfo.Repo,
		GitBranch: gitInfo.Branch,
		GitSHA:    gitInfo.ShortSHA,
		GitDirty:  gitInfo.Dirty,
		GitDirtyN: gitInfo.DirtyN,
		Session:   string(cfg.Session),
		MaxIter:   cfg.MaxIter,
		Objective: objective,
	})

	// Warn about unknown LOOP_* keys in loop.env (sorted for stable output)
	// so a typo like LOOP_MAX_ITERATIONS is not silently accepted as a runner
	// setting. These keys are not used by the runner, but they are still
	// exported to gates/hooks (via config.Extra), so say so honestly rather
	// than claiming they were ignored.
	if len(cfg.Unknown) > 0 {
		uks := append([]string(nil), cfg.Unknown...)
		sort.Strings(uks)
		for _, k := range uks {
			r.Warn("unknown loop.env key: " + k + " (not a runner setting; passed through to gates/hooks)")
		}
	}

	// Warn when the process environment silently overrode a key the recipe
	// set. An ambient LOOP_MAX_ITER in the operator's shell beating the cap in
	// loop.env is intended layering (flags and env win) but it is
	// invisible otherwise, and it has already bitten this repo's own tests.
	if len(cfg.Overridden) > 0 {
		oks := append([]string(nil), cfg.Overridden...)
		sort.Strings(oks)
		for _, k := range oks {
			r.Warn("process env overrides loop.env: " + k + " (env wins; unset it to use the recipe's value)")
		}
	}

	// Non-fatal manifest complaints: a mistyped key parses fine but changes
	// what the loop does, so say so rather than dropping it.
	for _, w := range man.Warnings {
		r.Warn(w)
	}

	// Per-run state shared across steps. The step bodies (runTurn/runGate/
	// runHook) are methods on runner so the iteration loop below reads as the
	// spec: act, check, feed the result back, repeat. cfg is owned by the
	// runner from here on; control `set` and the mend read rr.cfg.
	rr := &runner{
		cfg:         cfg,
		sessPolicy:  session.Policy{Mode: cfg.Session, SessionTurns: cfg.SessionTurns, ForkPercent: cfg.ForkPercent},
		r:           r,
		opts:        opts,
		ctx:         ctx,
		id:          id,
		loopDir:     loopDir,
		workroot:    workroot,
		stateDir:    stateDir,
		branchName:  branchName,
		gateLogPath: filepath.Join(stateDir, "gate-log.md"),
		handoffPath: filepath.Join(stateDir, "handoff.md"),
		mendPath:    filepath.Join(stateDir, "mend.md"),
		briefPath:   filepath.Join(stateDir, "brief.md"),
		ledgerPath:  filepath.Join(stateDir, "ledger.json"),
		ledger:      resumedLedger,
		mendBytes:   resumedMend,
		startSHA:    startSHA,
		freezeBase:  freezeBase,
		runStart:    runStart,
		sessID:      id,
	}
	paused := false

	// summary prints the end-of-run footer. result is one of
	// success|fail|stopped|done; iterUsed is the last iteration reached.
	summary := func(result string, iterUsed int) {
		r.Summary(ui.Summary{
			Elapsed:    time.Since(runStart),
			Iterations: iterUsed,
			MaxIter:    rr.cfg.MaxIter,
			Result:     result,
			Branch:     branchName,
		})
	}

	// Assurance is fixed at startup. A later control `set` does not relabel
	// the run, and an empty model string is not pi's default.
	rr.returnPath = filepath.Join(stateDir, "return.md")
	rr.returnDisplay = returnRel(workroot, stateDir)
	rr.assurance, rr.gloss = mend.DecideAssurance(man, func(role string) string {
		return resolveModel(cfg, role)
	})
	if rr.assurance == mend.AssuranceSelfGraded || rr.assurance == mend.AssuranceVerdict {
		r.Warn(mend.SelfCheckWarn)
	}
	if opts.ResumeID == "" {
		// After the snapshot, before iteration 1. Do not delete loop/<id>.
		if err := rr.preflight(man); err != nil {
			rr.recipeNoTurn = true
			if rr.cfg.Branch {
				rr.recipeBranch = "loop/" + id
			}
			if werr := rr.recordResult(mend.ResultRecipe, 0); werr != nil {
				return 2, werr
			}
			rr.writeStatus(0, "recipe")
			summary("recipe", 0)
			return 2, err
		}
	} else if prev, err := loadStall(filepath.Join(stateDir, "stall.json")); err != nil {
		// A damaged file must not block a resume the operator asked for.
		// The next two matching failures still stall.
		r.Warn("stall.json unreadable; resume may take two iterations to stall (" + err.Error() + ")")
	} else {
		rr.prevStall = prev
	}
	showIter := startIter + 1
	if showIter < 1 {
		showIter = 1
	}
	if rr.cfg.MaxIter > 0 && showIter > rr.cfg.MaxIter {
		showIter = rr.cfg.MaxIter
	}
	if err := rr.writeReturn(mend.ResultRunning, showIter); err != nil {
		return 2, err
	}

	// lastIter is the iteration the run actually reached, for the final status
	// file and summary. It differs from MaxIter when the loop body never ran.
	lastIter := startIter
	for iter := startIter + 1; iter <= rr.cfg.MaxIter; iter++ {
		lastIter = iter
		if err := os.WriteFile(filepath.Join(stateDir, "iteration"), []byte(strconv.Itoa(iter)+"\n"), 0o644); err != nil {
			return 2, err
		}
		// Shared and fork sessions end with the iteration. The next turn's
		// Decide sees HasSession false and opens a new id.
		rr.hasSession = false
		rr.turnsThisIter = 0
		rr.checks = nil
		rr.failParts = nil
		rr.sawCompact = false
		rr.snapSettled()
		r.Iteration(iter, rr.cfg.MaxIter)
		rr.writeStatus(iter, "start")
		iterOK := true

		// Labeled so a step that must abort the rest of the iteration (a turn
		// that errored, a gate cut short by an operator stop) can break the
		// step loop. A bare `break` inside the type switch below only leaves
		// the switch, which silently ran the remaining steps — a gate could
		// then pass and report SUCCESS for an iteration whose model never ran.
	stepLoop:
		for _, step := range man.Steps {
			if stopped.Load() {
				break
			}
			// Control plane between steps.
			cmds, err := control.Consume(filepath.Join(stateDir, "control"))
			if err != nil {
				return 2, err
			}
			for _, cmd := range cmds {
				switch cmd.Kind {
				case control.Stop:
					if err := rr.recordResult(mend.ResultStopped, iter); err != nil {
						return 2, err
					}
					rr.writeStatus(iter, "stopped")
					r.Stopped(stateDisplay)
					summary("stopped", iter)
					return 1, nil
				case control.Pause:
					paused = true
				case control.Resume:
					paused = false
				case control.Set:
					rr.applyControlSet(cmd.Key, cmd.Value)
				case control.Unknown:
					r.Warn("unknown control: " + cmd.Raw)
				}
			}
			didPause := false
			for paused {
				if !didPause {
					r.Paused()
					didPause = true
				}
				select {
				case <-ctx.Done():
					// Signal stop while paused: do not write a durable
					// "stop" to the control file — that would poison a
					// later resume of this same run.
					if err := rr.recordResult(mend.ResultStopped, iter); err != nil {
						return 2, err
					}
					rr.writeStatus(iter, "stopped")
					r.Stopped(stateDisplay)
					summary("stopped", iter)
					return 1, nil
				case <-time.After(200 * time.Millisecond):
				}
				cmds, err := control.Consume(filepath.Join(stateDir, "control"))
				if err != nil {
					return 2, err
				}
				for _, cmd := range cmds {
					switch cmd.Kind {
					case control.Resume:
						paused = false
					case control.Stop:
						if err := rr.recordResult(mend.ResultStopped, iter); err != nil {
							return 2, err
						}
						rr.writeStatus(iter, "stopped")
						r.Stopped(stateDisplay)
						summary("stopped", iter)
						return 1, nil
					case control.Set:
						rr.applyControlSet(cmd.Key, cmd.Value)
					}
				}
			}
			if didPause {
				r.Resumed()
			}

			env := buildEnv(rr.cfg, id, loopDir, workroot, stateDir, branchName, iter, step.Name)

			switch step.Type {
			case manifest.Turn:
				tr := rr.runTurn(step, iter)
				if tr.failed {
					iterOK = false
				}
				if tr.broke {
					// The iteration did not run to completion, so it cannot
					// have demonstrated its objective — even if the turn was
					// required=0. Without this, a soft turn whose pi call
					// errored would abort the steps and still be scored ok.
					iterOK = false
					break stepLoop
				}
			case manifest.Gate:
				gr := rr.runGate(step, iter, env)
				if gr.recipe {
					rr.recipeGate = step.Name
					rr.recipeCode = gr.code
					rr.recipeIter = iter
					rr.recipeNoTurn = !rr.sawPi
					if err := rr.recordResult(mend.ResultRecipe, iter); err != nil {
						return 2, err
					}
					rr.writeStatus(iter, "recipe")
					summary("recipe", iter)
					return 2, nil
				}
				if gr.failed {
					iterOK = false
				}
				if gr.broke {
					iterOK = false
					break stepLoop
				}
			case manifest.Hook:
				rr.runHook(step, iter, env)
			}
		}

		if stopped.Load() {
			if err := rr.recordResult(mend.ResultStopped, iter); err != nil {
				return 2, err
			}
			rr.writeStatus(iter, "stopped")
			r.Stopped(stateDisplay)
			summary("stopped", iter)
			return 1, nil
		}

		// Mend after the iteration's steps, including none. A stop mid-iteration
		// does not get here, so resume of a partial iteration is refused until
		// both files exist from a finished iteration.
		if err := rr.finishIteration(iter); err != nil {
			return 2, err
		}
		if stop, err := rr.stall(iter, iterOK); err != nil {
			return 2, err
		} else if stop {
			summary("stalled", iter)
			return 1, nil
		}

		if iterOK && objective {
			if err := rr.recordResult(mend.ResultSuccess, iter); err != nil {
				return 2, err
			}
			rr.writeStatus(iter, "success")
			r.Success(iter, stateDisplay)
			summary("success", iter)
			return 0, nil
		}
	}

	// done stays SUCCESS=0. RESULT=done is the label. Do not overload SUCCESS.
	result := mend.ResultDone
	if objective {
		result = mend.ResultFail
	}
	if err := rr.recordResult(result, lastIter); err != nil {
		return 2, err
	}
	if objective {
		rr.writeStatus(lastIter, "failed")
		r.Fail(stateDisplay)
		summary("fail", lastIter)
		return 1, nil
	}
	rr.writeStatus(lastIter, "done")
	r.Done(stateDisplay)
	summary("done", lastIter)
	return 0, nil
}

// runner holds the state shared across the steps of an iteration. The step
// helpers runTurn/runGate/runHook are methods on it so Run's loop body stays
// small and reads like the spec.
type runner struct {
	cfg        config.Config
	sessPolicy session.Policy
	r          *ui.Renderer
	opts       Options
	ctx        context.Context

	id         string
	loopDir    string
	workroot   string
	stateDir   string
	branchName string

	gateLogPath string
	handoffPath string
	mendPath    string
	briefPath   string
	ledgerPath  string
	freezeBase  freeze.Baseline

	runStart time.Time

	assurance     string
	gloss         string
	returnPath    string
	returnDisplay string
	lastTurn      string

	// toolText is the latest tool_execution_start. Event handlers update it
	// and do not write status; the 30s timer is the writer during a turn.
	statusMu sync.Mutex
	toolText string

	ledger    mend.Ledger
	checks    []mend.Check
	failParts []string // required failures this iteration, in step order
	prevStall stallSnap
	snap      map[string]mend.Settled
	mendBytes []byte // last runner-rendered mend; attaches rewrite the file from this
	startSHA  string // diff root, read once; not reloaded from meta.env

	// sawPi is set once a pi process is started. A recipe stop uses it to
	// say whether any turn ran.
	sawPi bool

	stallSig     string
	stallHead    string
	recipeNoTurn bool
	recipeGate   string
	recipeCode   int
	recipeIter   int
	recipeBranch string

	// Session state, carried across turns within and across iterations.
	sessID           string
	turnsThisSession int
	turnsThisIter    int
	lastCtxPercent   int
	lastCtxKnown     bool
	ctxUnknownWarned bool
	lastCompacted    bool
	sawCompact       bool
	hasSession       bool
	warnedTrunc      bool
}

// turnResult is the outcome of a turn step.
type turnResult struct {
	failed bool // a required turn failed → iteration not ok
	broke  bool // the turn errored → abort the rest of the iteration
}

// gateResult is the outcome of a gate step.
type gateResult struct {
	failed bool // a required gate failed → iteration not ok
	broke  bool // the gate was stopped (ctx cancelled) → abort the iteration
	recipe bool // required gate exited 126 or 127 → stop the run
	code   int
}

// statusInterval is how often status is rewritten while pi is running.
// Events update the tool name in memory. They must not write the file on
// each delta; the timer is what moves the elapsed time when pi is silent.
var statusInterval = 30 * time.Second

// statusNow is the clock for that elapsed time. Tests advance it so a
// rewrite is visible without waiting out the wall-clock interval.
var statusNow = time.Now

// writeStatus writes the one-line liveness file read by `loop status`.
// The tool clause is omitted until a tool_execution_start has been seen.
func (rr *runner) writeStatus(iter int, phase string) {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	elapsed := int(statusNow().Sub(rr.runStart).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	line := fmt.Sprintf("iteration %d/%d · phase: %s · elapsed %ds", iter, rr.cfg.MaxIter, phase, elapsed)
	if rr.toolText != "" {
		line += " · tool " + rr.toolText
	}
	_ = os.WriteFile(filepath.Join(rr.stateDir, "status"), []byte(line+"\n"), 0o644)
}

// watchStatus rewrites status on statusInterval until stop. It does not
// wait for a pi event. A long provider wait emits nothing; the file still moves.
// stop waits until the goroutine has exited so a late tick cannot overwrite
// the next phase's line.
func (rr *runner) watchStatus(iter int, phase string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(statusInterval)
		defer t.Stop()
		var ctxDone <-chan struct{}
		if rr.ctx != nil {
			ctxDone = rr.ctx.Done()
		}
		for {
			select {
			case <-stop:
				return
			case <-ctxDone:
				return
			case <-t.C:
				rr.writeStatus(iter, phase)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func (rr *runner) noteTool(name, arg string) {
	rr.statusMu.Lock()
	defer rr.statusMu.Unlock()
	name = strings.TrimSpace(name)
	arg = strings.TrimSpace(arg)
	if name == "" {
		rr.toolText = ""
		return
	}
	if arg != "" {
		rr.toolText = name + " " + arg
		return
	}
	rr.toolText = name
}

func (rr *runner) clearTool() { rr.noteTool("", "") }

// onTurnEvent updates the in-memory tool name from tool_execution_start.
// It does not write status. Other events may still draw the live UI line.
func (rr *runner) onTurnEvent(ev pi.Event, turnStart time.Time) {
	switch {
	case ev.Type == "tool_execution_start" && ev.ToolName != "":
		arg := shortToolArg(ev.Raw)
		rr.noteTool(ev.ToolName, arg)
		if rr.r != nil {
			rr.r.Tool(ev.ToolName, arg)
		}
	case ev.ToolName != "":
		if rr.r != nil {
			rr.r.Tool(ev.ToolName, shortToolArg(ev.Raw))
		}
	case ev.TextDelta != "" && rr.opts.Verbose:
		if rr.r != nil {
			rr.r.Assistant(ev.TextDelta)
		}
	}
}

// recordResult rewrites return.md and meta.env. SUCCESS=1 only for success.
// done (no objective, cap reached, exit 0) stays SUCCESS=0 with RESULT=done.
func (rr *runner) recordResult(result string, iter int) error {
	if err := rr.writeReturn(result, iter); err != nil {
		return err
	}
	line := "SUCCESS=0"
	if result == mend.ResultSuccess {
		line = "SUCCESS=1"
	}
	appendMeta(rr.stateDir, line)
	rr.r.QuietLine(result, iter, rr.cfg.MaxIter, rr.assurance, rr.returnDisplay)
	return nil
}

func (rr *runner) writeReturn(result string, iter int) error {
	facts := rr.facts(iter)
	body := mend.RenderReturn(mend.Page{
		Result:         result,
		Assurance:      rr.assurance,
		Gloss:          rr.gloss,
		Iter:           iter,
		MaxIter:        rr.cfg.MaxIter,
		Elapsed:        statusNow().Sub(rr.runStart),
		Branch:         facts.Branch,
		BranchText:     rr.branchText(),
		Workroot:       rr.workroot,
		Head:           facts.Head,
		Checks:         facts.Checks,
		Diff:           facts.Diff,
		Mend:           filepath.ToSlash(filepath.Join(relState(rr.loopDir, rr.stateDir), "mend.md")),
		GateLog:        filepath.ToSlash(filepath.Join(relState(rr.loopDir, rr.stateDir), "gate-log.md")),
		LastTurn:       rr.lastTurn,
		StallSignature: rr.stallSig,
		StallHead:      rr.stallHead,
		RecipeNoTurn:   rr.recipeNoTurn,
		RecipeGate:     rr.recipeGate,
		RecipeCode:     rr.recipeCode,
		RecipeIter:     rr.recipeIter,
		RecipeBranch:   rr.recipeBranch,
	})
	if err := os.WriteFile(rr.returnPath, []byte(body), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(rr.loopDir, "state", "CURRENT_RETURN"), []byte(rr.returnDisplay+"\n"), 0o644); err != nil {
		return err
	}
	return setMeta(rr.stateDir, []string{"RESULT", "ASSURANCE", "RETURN"}, map[string]string{
		"RESULT":    result,
		"ASSURANCE": rr.assurance,
		"RETURN":    rr.returnPath,
	})
}

// branchText is the Next-paragraph phrase. LOOP_BRANCH=1 names loop/<id>.
// Anything else is the current branch, not a merge.
func (rr *runner) branchText() string {
	if rr.cfg.Branch {
		name := rr.branchName
		if name == "" {
			name = "loop/" + rr.id
		}
		return "branch " + name
	}
	return "the current branch"
}

// runTurn executes one pi turn: resolve the session decision, build the
// request, stream live events, react to compaction, and evaluate a soft
// verdict. It mutates the runner's session state and returns whether the
// iteration is still ok and whether the step loop should break (turn error).
func (rr *runner) runTurn(step manifest.Step, iter int) turnResult {
	defer func() {
		rr.commitProposal(iter, step.Name)
		rr.writeBrief(iter)
		rr.turnsThisIter++
	}()
	t0 := time.Now()
	modelID := resolveModel(rr.cfg, step.Model)
	detail := modelID
	if detail == "" {
		detail = "default"
	}
	rr.r.StepStart("turn", step.Name, detail)
	rr.lastTurn = filepath.ToSlash(filepath.Join(relState(rr.loopDir, rr.stateDir), fmt.Sprintf("turn-%d-%s.md", iter, step.Name)))
	rr.writeStatus(iter, "turn "+step.Name)

	dec := rr.sessPolicy.Decide(session.State{
		TurnsThisSession: rr.turnsThisSession,
		ContextPercent:   rr.lastCtxPercent,
		ContextKnown:     rr.lastCtxKnown,
		Compacted:        rr.lastCompacted,
		HasSession:       rr.hasSession,
	})
	// Consume compaction flag after deciding.
	rr.lastCompacted = false

	req := pi.Request{
		PiPath:         rr.cfg.PiPath,
		Model:          modelID,
		Approve:        rr.cfg.Approve,
		System:         capPrompt(step.System),
		NoContextFiles: rr.cfg.NoContextFiles,
		PromptFile:     resolvePath(rr.loopDir, step.Path),
		Context:        rr.cfg.Context,
		WorkRoot:       rr.workroot,
		Ctx:            rr.ctx,
	}
	// mend.md after the first iteration. Rewrite it from the runner's copy
	// first, so a mid-turn edit does not reach this pi process. brief.md
	// only on a later turn of this iteration. Not the session, turn files,
	// gate log, or handoff stub.
	if iter > 1 && rr.restoreMend() {
		req.Handoff = rr.mendPath
	}
	if rr.turnsThisIter > 0 && briefAttachable(rr.briefPath) {
		req.Brief = rr.briefPath
	}
	switch {
	case !dec.UseSession:
		// none — leave SessionID empty → --no-session. No stats probe.
	case dec.Action == session.New:
		// Turn cap, compaction, and a known percent cut all land here.
		// A new id is empty. Do not pass pi --fork; that copies the transcript.
		rr.sessID = fmt.Sprintf("%s-%d-%s", rr.id, iter, step.Name)
		rr.turnsThisSession = 0
		rr.hasSession = true
		req.SessionID = rr.sessID
		req.SessionDir = filepath.Join(rr.stateDir, "sessions")
	default: // Continue
		req.SessionID = rr.sessID
		req.SessionDir = filepath.Join(rr.stateDir, "sessions")
	}

	turnBase := filepath.Join(rr.stateDir, fmt.Sprintf("turn-%d-%s", iter, step.Name))
	req.StdoutFile = turnBase + ".md"
	req.JSONLFile = turnBase + ".jsonl"
	req.StderrFile = turnBase + ".err"

	// Live tool line: stream tool events as they arrive instead of only after
	// the turn ends. The handler records the tool name and does not write status.
	// Context percent is not on this stream; the probe prints it.
	turnStart := t0
	req.OnEvent = func(ev pi.Event) {
		rr.onTurnEvent(ev, turnStart)
	}

	var (
		judge   judgeTurn
		judging bool
	)
	if step.Scorecard != "" {
		j, tr, cont := rr.prepareJudge(step, iter, t0)
		if !cont {
			return tr
		}
		judge = j
		judging = true
		// The only judging argv. bash and edit are not on it. --no-extensions
		// stops a project extension from putting them back.
		req.NoExtensions = true
		req.Tools = append([]string(nil), judgingTools...)
		req.Ask = j.askPath
	}
	scoreOut := ""
	if judging {
		scoreOut = judge.outPath
	}
	req.RunnerLine = capPrompt(runnerCourtesy(rr.stateDir, iter, step.Name, scoreOut))
	req.ExtraEnv = piPathEnv(rr.stateDir, iter, step.Name, scoreOut)

	// The timer starts only once pi is about to run. A judge that never
	// starts pi does not need a heartbeat beyond the step-start line.
	stopStatus := rr.watchStatus(iter, "turn "+step.Name)
	defer func() {
		stopStatus()
		rr.clearTool()
	}()
	rr.sawPi = true
	res, err := pi.Run(req)
	elapsed := int(time.Since(t0).Seconds())
	// pi.Run returns a partial Result on a non-zero exit. Record compaction
	// before that error so the next turn does not continue a session pi
	// already summarized. allow still only skips the warning and the
	// compaction failure; every mode cuts.
	if res.Compacted {
		rr.lastCompacted = true
		rr.sawCompact = true
	}
	// Percent comes from the probe, not the json stream. A failed probe does
	// not fail the turn: the turn already happened.
	if dec.UseSession {
		rr.recordContext(req, elapsed)
	}
	if judging {
		after, herr := hashRecipe(rr.loopDir)
		if herr != nil || after != judge.before {
			// The filled file is not the check. Readable is false and the
			// error string is fixed, including when the second walk itself fails.
			const msg = "recipe changed during judge"
			rr.noteUnreadable(step, msg)
			appendLog(rr.gateLogPath, fmt.Sprintf("SCORECARD %s: UNREADABLE\n%s\n", step.Name, msg))
			rr.r.StepDone(false, msg, elapsed)
			// A judge that edits the recipe fails the iteration even when
			// the scorecard is soft. Same as a pi crash: do not keep going.
			return turnResult{broke: true}
		}
	}
	if err != nil {
		rr.r.StepDone(false, "errored", elapsed)
		appendLog(rr.gateLogPath, fmt.Sprintf("TURN %s: ERROR\n%s\n\n", step.Name, err.Error()))
		if step.Required {
			return turnResult{failed: true, broke: true}
		}
		return turnResult{broke: true}
	}
	// Assistant text was already streamed to the UI via OnEvent text deltas
	// when -v is on; res.Text is kept for the verdict match and the turn file.
	if dec.UseSession {
		rr.turnsThisSession++
		rr.hasSession = true
	}

	note := "done"
	ok := true
	if res.Compacted {
		rr.lastCompacted = true
		switch rr.cfg.Compact {
		case config.CompactFail:
			ok = false
			note = "compacted"
		case config.CompactWarn:
			rr.r.Warn("compaction detected; next turn will start a new session")
			// Force new session next time via lastCompacted.
		case config.CompactAllow:
			// do nothing
		}
	}

	if judging {
		applyScorecard(rr, step, judge, &ok, &note)
	}

	// Verdict check runs BEFORE StepDone so a failed required verdict renders
	// as a failing step (not a passing one) and reaches the UI/reporter.
	verdictMatched := true
	verdictEvaluated := false
	if step.Verdict != "" && step.Scorecard == "" && ok {
		verdictEvaluated = true
		verdictMatched = matchVerdict(step.Verdict, res.Text)
		appendLog(rr.gateLogPath, fmt.Sprintf("VERDICT %s: %s\n",
			step.Name, map[bool]string{true: "PASS", false: "FAIL"}[verdictMatched]))
		if !verdictMatched && step.Required {
			ok = false
			note = fmt.Sprintf("FAIL: verdict (%s not found)", step.Verdict)
		}
	}
	rr.r.StepDone(ok, note, elapsed)
	// Emit the verdict event / soft marker only when the verdict was actually
	// evaluated. A turn that compacted (ok=false before the verdict check)
	// skips the verdict; reporting matched=true for it would mislead JSON
	// consumers.
	if verdictEvaluated {
		rr.r.Verdict(step.Name, verdictMatched, step.Required)
	}
	if step.Required && !ok {
		return turnResult{failed: true}
	}
	return turnResult{}
}

// recordContext probes the session the turn just used. none does not call
// this. Unknown is not stored as a real 0, and the warning is once per run.
func (rr *runner) recordContext(req pi.Request, elapsedSec int) {
	pct, known, _ := pi.Probe(pi.ProbeRequest{
		PiPath:     req.PiPath,
		SessionID:  req.SessionID,
		SessionDir: req.SessionDir,
		WorkRoot:   rr.workroot,
		Model:      req.Model,
	})
	if known {
		rr.lastCtxPercent = pct
		rr.lastCtxKnown = true
		rr.r.Context(pct, elapsedSec)
		return
	}
	rr.lastCtxPercent = 0
	rr.lastCtxKnown = false
	if !rr.ctxUnknownWarned {
		rr.ctxUnknownWarned = true
		rr.r.Warn("context unknown")
	}
}

// judgingTools is the only tool list a scorecard turn passes. grep and find
// are off unless named. write is how the judge creates the JSON file.
var judgingTools = []string{"read", "grep", "find", "ls", "write"}

const promptCap = 1024

type judgeTurn struct {
	card    scorecard.Card
	outPath string
	askPath string
	before  string
}

// prepareJudge parses the card, writes the ask file under state/, and hashes
// the .loop directory. A card that will not parse is unreadable: required fails
// the iteration, soft is logged and the turn is skipped. cont is false when
// the caller should return tr without starting pi.
func (rr *runner) prepareJudge(step manifest.Step, iter int, t0 time.Time) (judgeTurn, turnResult, bool) {
	elapsed := int(time.Since(t0).Seconds())
	card, err := scorecard.ParseCard(resolvePath(rr.loopDir, step.Scorecard))
	if err != nil {
		rr.noteUnreadable(step, err.Error())
		appendLog(rr.gateLogPath, fmt.Sprintf("SCORECARD %s: UNREADABLE\n%s\n", step.Name, err.Error()))
		if step.Required {
			rr.r.StepDone(false, "UNREADABLE", elapsed)
			return judgeTurn{}, turnResult{failed: true}, false
		}
		rr.r.StepDone(true, "UNREADABLE", elapsed)
		return judgeTurn{}, turnResult{}, false
	}
	cardsDir := filepath.Join(rr.stateDir, "cards")
	if err := os.MkdirAll(cardsDir, 0o755); err != nil {
		rr.r.StepDone(false, "errored", elapsed)
		appendLog(rr.gateLogPath, fmt.Sprintf("TURN %s: ERROR\n%s\n\n", step.Name, err.Error()))
		return judgeTurn{}, turnResult{broke: true}, false
	}
	base := fmt.Sprintf("%d-%s", iter, step.Name)
	j := judgeTurn{
		card:    card,
		outPath: filepath.Join(cardsDir, base+".json"),
		askPath: filepath.Join(cardsDir, base+".ask.md"),
	}
	if err := writeAsk(j.askPath, card, j.outPath); err != nil {
		rr.r.StepDone(false, "errored", elapsed)
		appendLog(rr.gateLogPath, fmt.Sprintf("TURN %s: ERROR\n%s\n\n", step.Name, err.Error()))
		return judgeTurn{}, turnResult{broke: true}, false
	}
	sum, err := hashRecipe(rr.loopDir)
	if err != nil {
		rr.r.StepDone(false, "errored", elapsed)
		appendLog(rr.gateLogPath, fmt.Sprintf("TURN %s: ERROR\n%s\n\n", step.Name, err.Error()))
		return judgeTurn{}, turnResult{broke: true}, false
	}
	j.before = sum
	return j, turnResult{}, true
}

func applyScorecard(rr *runner, step manifest.Step, judge judgeTurn, ok *bool, note *string) {
	raw, err := os.ReadFile(judge.outPath)
	if err != nil {
		raw = nil
	}
	outcome := scorecard.Score(judge.card, raw)
	status := "PASS"
	detail := outcome.Render
	switch {
	case !outcome.Readable:
		status = "UNREADABLE"
		detail = outcome.Error
	case !outcome.Passed:
		status = "FAIL"
		detail = outcome.Render + "\n" + formatMarks(outcome.Marks)
	default:
		detail = outcome.Render + "\n" + formatMarks(outcome.Marks)
	}
	appendLog(rr.gateLogPath, fmt.Sprintf("SCORECARD %s: %s\n%s\n", step.Name, status, detail))
	rr.noteScore(step, judge.outPath, outcome)
	if !outcome.Readable {
		if step.Required {
			*ok = false
			*note = "UNREADABLE"
		} else if *ok {
			*note = "UNREADABLE"
		}
		return
	}
	if !outcome.Passed {
		if step.Required {
			*ok = false
		}
		if *ok || step.Required {
			*note = outcome.Render
		}
	}
}

func formatMarks(marks []scorecard.Mark) string {
	var b strings.Builder
	for _, m := range marks {
		label := strconv.Itoa(m.Value)
		if m.Max <= 1 {
			label = "unmet"
			if m.Max > 0 && m.Value >= m.Max {
				label = "met"
			}
		}
		fmt.Fprintf(&b, "%s %s: %s\n", m.ID, label, m.Because)
	}
	return b.String()
}

func writeAsk(path string, card scorecard.Card, outPath string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Write only this JSON file and no other path:\n%s\n\n", outPath)
	b.WriteString("The file is one JSON object. The only top-level key is \"items\".\n")
	b.WriteString("Each element has \"id\", \"mark\", and \"because\".\n")
	b.WriteString("because is one line, 1 to 200 Unicode code points, and must not contain a newline.\n")
	b.WriteString("Do not include a \"passed\" field. The runner applies the rule.\n\n")
	for _, it := range card.Items {
		if it.Scale == 0 {
			fmt.Fprintf(&b, "ITEM %s binary\n", it.ID)
			b.WriteString("mark: the string met or unmet\n")
		} else {
			fmt.Fprintf(&b, "ITEM %s scale %d\n", it.ID, it.Scale)
			fmt.Fprintf(&b, "mark: an integer 0 through %d, or met (means %d) or unmet (means 0)\n", it.Scale, it.Scale)
		}
		if it.Required {
			b.WriteString("required\n")
		} else {
			b.WriteString("optional\n")
		}
		b.WriteString(it.Text)
		if !strings.HasSuffix(it.Text, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func runnerCourtesy(stateDir string, iter int, name, scoreOut string) string {
	var b strings.Builder
	b.WriteString("Facts outrank settled claims.")
	if scoreOut != "" {
		b.WriteString(" Write only the scorecard JSON at ")
		b.WriteString(scoreOut)
		b.WriteString(".")
	}
	fmt.Fprintf(&b, " mend: %s brief: %s proposal: %s",
		filepath.Join(stateDir, "mend.md"),
		filepath.Join(stateDir, "brief.md"),
		filepath.Join(stateDir, "proposals", fmt.Sprintf("%d-%s.json", iter, name)))
	return b.String()
}

func piPathEnv(stateDir string, iter int, name, scoreOut string) []string {
	env := make([]string, 0, 5)
	if scoreOut != "" {
		env = append(env, "LOOP_SCORECARD_OUT="+scoreOut)
	}
	env = append(env,
		"LOOP_PROPOSAL_OUT="+filepath.Join(stateDir, "proposals", fmt.Sprintf("%d-%s.json", iter, name)),
		"LOOP_MEND="+filepath.Join(stateDir, "mend.md"),
		"LOOP_BRIEF="+filepath.Join(stateDir, "brief.md"),
		"LOOP_RETURN="+filepath.Join(stateDir, "return.md"),
	)
	return env
}

func capPrompt(s string) string {
	if len(s) <= promptCap {
		return s
	}
	s = s[:promptCap]
	for s != "" && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// hashRecipe digests regular files under the .loop directory except state/.
// git status is the wrong check: .loop/.gitignore is *, so a judge can edit
// a gate script and the diffstat stays empty.
func hashRecipe(loopDir string) (string, error) {
	var rels []string
	err := filepath.Walk(loopDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(loopDir, path)
		if err != nil {
			return err
		}
		if rel == "state" || strings.HasPrefix(rel, "state"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		rels = append(rels, rel)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)
	h := sha256.New()
	for _, rel := range rels {
		b, err := os.ReadFile(filepath.Join(loopDir, rel))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\n%d\n", rel, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// runGate executes one gate step: the built-in loop:frozen check, or an
// executable script. It logs the outcome to gate-log.md and returns the
// result for the iteration loop. The exit code is recorded on the mend, not pasted.
func (rr *runner) runGate(step manifest.Step, iter int, env []string) gateResult {
	defer func() { rr.writeBrief(iter) }()
	t0 := time.Now()
	detail := ""
	if step.Required {
		detail = "required"
	}
	rr.r.StepStart("gate", step.Name, detail)
	rr.writeStatus(iter, "gate "+step.Name)

	var (
		gateOK   bool
		gateOut  string
		gateExit int
	)
	if step.Path == "loop:frozen" {
		err := rr.freezeBase.Check(rr.workroot, filepath.Join(rr.stateDir, "frozen"))
		gateOK = err == nil
		if err != nil {
			gateOut = err.Error()
			gateExit = 1
		} else {
			gateOut = "ok"
			gateExit = 0
		}
	} else {
		script := resolvePath(rr.loopDir, step.Path)
		cmd := exec.CommandContext(rr.ctx, script)
		ownProcessGroup(cmd)
		cmd.Dir = rr.workroot
		cmd.Env = env
		cmd.Stdin = nil
		if f, err := os.Open(os.DevNull); err == nil {
			cmd.Stdin = f
			defer f.Close()
		}
		outb, err := cmd.CombinedOutput()
		gateOut = string(outb)
		if err == nil {
			gateOK = true
			gateExit = 0
		} else if ee, ok := err.(*exec.ExitError); ok {
			gateExit = ee.ExitCode()
		} else if code, ok := spawnExit(err); ok {
			// The process never started. ENOENT (including a missing shebang
			// interpreter) is 127. EACCES is 126. The output text is not the signal.
			gateExit = code
		} else {
			gateExit = 1
		}
	}
	elapsed := int(time.Since(t0).Seconds())

	// An operator stop (SIGINT/SIGTERM) cancels ctx mid-gate; that is not a
	// gate failure, so log and report it as stopped.
	if rr.ctx.Err() != nil {
		appendLog(rr.gateLogPath, fmt.Sprintf("GATE %s: STOPPED\n\n", step.Name))
		rr.r.StepDone(false, "stopped", elapsed)
		return gateResult{broke: true}
	}

	rr.noteGate(step, iter, gateOK, gateExit, gateOut)
	appendLog(rr.gateLogPath, fmt.Sprintf("GATE %s: %s\n%s\n", step.Name, map[bool]string{true: "OK", false: "FAIL"}[gateOK], gateOut))

	if gateOK {
		rr.r.StepDone(true, "OK", elapsed)
		return gateResult{}
	}
	note := "FAIL"
	if d := strings.TrimSpace(gateOut); d != "" {
		if i := strings.IndexByte(d, '\n'); i >= 0 {
			d = d[:i]
		}
		if len(d) > 80 {
			d = d[:80] + "…"
		}
		note = "FAIL: " + d
	}
	rr.r.StepDone(false, note, elapsed)
	if strings.TrimSpace(gateOut) != "" {
		rr.r.GateDetail(gateOut)
	}
	// 126 and 127 mean the gate could not be executed. A failing test is
	// exit 1 even when its output says "command not found".
	if step.Required && (gateExit == 126 || gateExit == 127) {
		return gateResult{failed: true, recipe: true, code: gateExit}
	}
	return gateResult{failed: step.Required}
}

// spawnExit maps a failed exec to the code a shell would have returned.
// A test that starts and exits 1 is not this path.
func spawnExit(err error) (int, bool) {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, syscall.ENOENT):
		return 127, true
	case errors.Is(err, syscall.EACCES):
		return 126, true
	default:
		return 0, false
	}
}

// runHook executes one hook step. Hooks are fire-and-forget: their output is
// logged but they never fail the iteration.
func (rr *runner) runHook(step manifest.Step, iter int, env []string) {
	defer func() { rr.writeBrief(iter) }()
	t0 := time.Now()
	rr.r.StepStart("hook", step.Name, "")
	rr.writeStatus(iter, "hook "+step.Name)
	script := resolvePath(rr.loopDir, step.Path)
	cmd := exec.CommandContext(rr.ctx, script)
	ownProcessGroup(cmd)
	cmd.Dir = rr.workroot
	cmd.Env = env
	if f, err := os.Open(os.DevNull); err == nil {
		cmd.Stdin = f
		defer f.Close()
	}
	outb, _ := cmd.CombinedOutput()
	appendLog(rr.gateLogPath, fmt.Sprintf("HOOK %s\n%s\n", step.Name, string(outb)))
	rr.r.StepDone(true, "ran", int(time.Since(t0).Seconds()))
}

func newID() string {
	return time.Now().UTC().Format("20060102T150405Z") + "-" + strconv.Itoa(os.Getpid())
}

func gitWorkroot(loopDir string) (string, error) {
	cmd := exec.Command("git", "-C", loopDir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("workroot: %s is not inside a git repo (run `git init` first)", loopDir)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitCurrentBranch(workroot string) (string, error) {
	cmd := exec.Command("git", "-C", workroot, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func setupBranch(workroot, base, id, loopDir string) error {
	// Refuse a dirty tree, but tolerate untracked files that are part of the
	// loop's own recipe rather than the user's work-in-progress: everything
	// under the .loop directory (loop.env, manifest, TODO.md, prompts/,
	// gates/, gitignored state/). Without this, `loop init && loop run` (the
	// documented first-run flow, with LOOP_BRANCH=1 by default) could never
	// start, because init leaves .loop untracked. A gitignored .loop never
	// shows up here at all; this is the fallback for when it is committed or
	// merely untracked. Modified tracked files and untracked files outside the
	// .loop directory still refuse. Stall uses the same tolerance so .loop is not
	// progress.
	if path, err := dirtyWorktreePath(workroot, loopDir); err != nil {
		return err
	} else if path != "" {
		return fmt.Errorf("worktree not clean — commit or stash before a branch loop, or pass --branch=false to run on the current tree: %s", path)
	}
	branch := "loop/" + id
	backup := "backup/loop-" + id
	if err := exec.Command("git", "-C", workroot, "rev-parse", "--verify", base).Run(); err != nil {
		return fmt.Errorf("no branch %s — set LOOP_BRANCH_BASE or pass --base BRANCH", base)
	}
	_ = exec.Command("git", "-C", workroot, "branch", backup, base).Run()
	if err := exec.Command("git", "-C", workroot, "checkout", "-b", branch, base).Run(); err != nil {
		return fmt.Errorf("create %s failed: %w", branch, err)
	}
	return nil
}

func writeMeta(stateDir, id string, cfg config.Config, workroot, start string) error {
	base, _ := exec.Command("git", "-C", workroot, "rev-parse", cfg.BranchBase).Output()
	var b strings.Builder
	fmt.Fprintf(&b, "LOOP_ID=%s\n", id)
	if cfg.Branch {
		fmt.Fprintf(&b, "LOOP_BRANCH_NAME=loop/%s\n", id)
	}
	fmt.Fprintf(&b, "STARTED_AT=%s\nBASE=%s\nLOOP_SESSION=%s\nLOOP_MAX_ITER=%d\n",
		time.Now().UTC().Format(time.RFC3339),
		strings.TrimSpace(string(base)), cfg.Session, cfg.MaxIter)
	// START is the diff root the caller already resolved. BASE is the branch
	// point, not the diff root. The runner keeps start in memory and does
	// not read this line back while rendering.
	if start != "" {
		fmt.Fprintf(&b, "START=%s\n", start)
	}
	return os.WriteFile(filepath.Join(stateDir, "meta.env"), []byte(b.String()), 0o644)
}

// setMeta replaces keys in place so a running RESULT is not left above the
// final one. New keys are appended in the given order.
func setMeta(stateDir string, order []string, vals map[string]string) error {
	path := filepath.Join(stateDir, "meta.env")
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	seen := map[string]bool{}
	var out []string
	for _, line := range lines {
		k, _, ok := strings.Cut(line, "=")
		if !ok {
			out = append(out, line)
			continue
		}
		if _, repl := vals[k]; repl {
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k+"="+vals[k])
			continue
		}
		out = append(out, line)
	}
	for _, k := range order {
		if seen[k] {
			continue
		}
		out = append(out, k+"="+vals[k])
	}
	body := strings.Join(out, "\n")
	if body != "" {
		body += "\n"
	}
	return os.WriteFile(path, []byte(body), 0o644)
}

// returnRel is the path a human pastes. It is relative to the workroot when
// the state dir lives inside it (.loop/state/<id>/return.md). Temp dirs on
// macOS are reached through a symlink, and git reports the resolved
// toplevel, so both sides are evaluated before the relative cut. A state
// dir outside the workroot (one-shot) stays absolute.
func returnRel(workroot, stateDir string) string {
	abs := filepath.Join(evalPath(stateDir), "return.md")
	if rel, err := filepath.Rel(evalPath(workroot), abs); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(abs)
}

func evalPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil && r != "" {
		return r
	}
	return p
}

func appendMeta(stateDir, line string) {
	f, err := os.OpenFile(filepath.Join(stateDir, "meta.env"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s\nFINISHED_AT=%s\n", line, time.Now().UTC().Format(time.RFC3339))
}

func appendLog(path, s string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(s)
}

func readIntFile(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func resolvePath(loopDir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(loopDir, p)
}

func resolveModel(cfg config.Config, role string) string {
	if role == "" {
		return ""
	}
	if m, ok := cfg.Models[strings.ToLower(role)]; ok {
		return m
	}
	// Also try as direct model id if it looks like one.
	if strings.Contains(role, "/") {
		return role
	}
	return ""
}

func buildEnv(cfg config.Config, id, loopDir, workroot, stateDir, branch string, iter int, phase string) []string {
	// glibc getenv returns the first match. One entry per key, with the
	// values this run computed written last, so a stale LOOP_* from Extra
	// cannot hide them.
	env := make(map[string]string)
	for _, e := range os.Environ() {
		k, v, ok := strings.Cut(e, "=")
		if !ok || strings.HasPrefix(k, "LOOP_") {
			continue
		}
		env[k] = v
	}
	for _, e := range cfg.Environ() {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		env[k] = v
	}
	env["LOOP_ID"] = id
	env["LOOP_ROOT"] = loopDir
	env["LOOP_WORKROOT"] = workroot
	env["LOOP_STATE_DIR"] = stateDir
	env["LOOP_BRANCH_NAME"] = branch
	env["LOOP_ITERATION"] = strconv.Itoa(iter)
	env["LOOP_PHASE"] = phase
	env["LOOP_LOG"] = filepath.Join(stateDir, "gate-log.md")
	env["LOOP_MEND"] = filepath.Join(stateDir, "mend.md")
	env["LOOP_BRIEF"] = filepath.Join(stateDir, "brief.md")
	env["LOOP_RETURN"] = filepath.Join(stateDir, "return.md")

	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// goalFile is the operator-written statement of what this loop is for. It
// lives in the .loop directory, next to loop.env and the prompts: everything needed
// to set up a loop is in one directory, and that directory is scratch.
const goalFile = "TODO.md"

// loadGoal returns the loop's objective: the first non-heading line of
// <loopDir>/TODO.md, else the first heading's text, else LOOP_CONTEXT.
func loadGoal(loopDir, context string) string {
	b, err := os.ReadFile(filepath.Join(loopDir, goalFile))
	if err != nil {
		return context
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Skip pure headings; use the first body line as the goal.
		if strings.HasPrefix(line, "#") {
			continue
		}
		return line
	}
	// No body line: fall back to first heading text.
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "#"))
		if line != "" {
			return line
		}
	}
	return context
}

// loadConstraints returns <loopDir>/CONSTRAINTS.md, the standing rules copied
// into every mend. Like the goal file, it is part of the recipe and so
// lives in the .loop directory.
func loadConstraints(loopDir string) string {
	b, err := os.ReadFile(filepath.Join(loopDir, "CONSTRAINTS.md"))
	if err != nil {
		return ""
	}
	return string(b)
}

// applyControlSet overlays one control-file key. An illegal session or
// compact value is not applied: the run keeps the mode it already resolved.
func (rr *runner) applyControlSet(key, val string) {
	if err := applySet(&rr.cfg, key, val); err != nil {
		rr.r.Warn(err.Error() + " (left unchanged)")
		return
	}
	rr.sessPolicy.Mode = rr.cfg.Session
	rr.sessPolicy.SessionTurns = rr.cfg.SessionTurns
	rr.sessPolicy.ForkPercent = rr.cfg.ForkPercent
}

func applySet(cfg *config.Config, key, val string) error {
	switch key {
	case "LOOP_MAX_ITER":
		if n, err := strconv.Atoi(val); err == nil {
			cfg.MaxIter = n
		}
	case "LOOP_SESSION":
		mode, err := config.ParseSessionMode(val)
		if err != nil {
			return err
		}
		cfg.Session = mode
	case "LOOP_SESSION_TURNS":
		if n, err := strconv.Atoi(val); err == nil {
			cfg.SessionTurns = n
		}
	case "LOOP_FORK_PERCENT":
		if n, err := strconv.Atoi(val); err == nil {
			cfg.ForkPercent = n
		}
	case "LOOP_COMPACT":
		mode, err := config.ParseCompactMode(val)
		if err != nil {
			return err
		}
		cfg.Compact = mode
	case "LOOP_CONTEXT":
		cfg.Context = val
	default:
		if role, ok := strings.CutPrefix(key, "LOOP_"); ok {
			if m, ok := strings.CutSuffix(role, "_MODEL"); ok {
				if cfg.Models == nil {
					cfg.Models = map[string]string{}
				}
				cfg.Models[strings.ToLower(m)] = val
			}
		}
	}
	return nil
}

// matchVerdict reports whether the model's turn output contains the verdict
// pattern on its own line. A verdict like `^VERDICT: PASS` must hit on its
// own line even when the model writes prose before it: `(?m)` makes ^/$
// anchor at line boundaries (idempotent if the pattern already carries it).
// A bad pattern falls back to a literal substring contains.
func matchVerdict(pattern, text string) bool {
	if re, err := regexp.Compile("(?m)" + pattern); err == nil {
		return re.MatchString(text)
	}
	return strings.Contains(text, pattern)
}

func relState(loopDir, stateDir string) string {
	rel, err := filepath.Rel(loopDir, stateDir)
	if err != nil {
		return stateDir
	}
	return rel
}

// ownProcessGroup puts cmd in its own process group and arranges for the
// whole group to be killed (not just the leader) when its context is
// cancelled, so orphaned grandchildren (e.g. `sleep` under a shell script)
// do not keep the run hanging on SIGINT/SIGTERM.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		return os.ErrProcessDone
	}
	cmd.WaitDelay = 5 * time.Second
}

func fileIsTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// shortToolArg returns a short, human-readable snippet of a tool's first
// argument (e.g. "read loader.go", "bash go test") for the live tool line.
func shortToolArg(ev map[string]any) string {
	args, _ := ev["args"].(map[string]any)
	if args == nil {
		return ""
	}
	// Common pi tool args: command, path, file_path, pattern.
	for _, k := range []string{"command", "path", "file_path", "file", "pattern", "query"} {
		if v, ok := args[k].(string); ok && v != "" {
			s := strings.ReplaceAll(v, "\n", " ")
			if len(s) > 60 {
				s = s[:60] + "…"
			}
			return s
		}
	}
	return ""
}
