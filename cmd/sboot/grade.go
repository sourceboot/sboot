// The local grade: resolve the lab, build once, then hand the staging root to the
// grading engine.
//
// ── WHAT CHANGED, AND WHY (the grading-engine distribution decision, 2026-08-02) ─
//
// Phase 4 of the Rust→Go port made `sboot test` judge IN PROCESS: harness/ imported
// platform/grader and scored the rubric itself. That was right about the drift
// problem and wrong about distribution — this binary is mirrored to a PUBLIC MIT
// repo, so linking the engine would have published the rubric evaluator, the
// guidance ladder and the lab schema under a licence that cannot be taken back.
//
// So the engine is now a separate program, `sboot-judge`, fetched per platform with
// the course spec and exec'd from the cache (cache.go, judgeBinary). Phase 4's real
// win is untouched: it is still ONE implementation, compiled once, linked by the
// server-side judge (platform/judgehttp) and shipped to the learner — a practice
// verdict and an official one cannot disagree by reimplementation. Only the call
// boundary moved, from a function call to a process.
//
// EVERYTHING A LEARNER SEES IS UNCHANGED, deliberately and down to the byte: the
// `── grading <lab>` header on stderr, the build output streamed live, the blank
// line, `  [PASS] desc (N pt)` per check with its guidance ladder underneath,
// `  score: got/total`, and the ✅/❌ closer. So are the exit codes: 2 for "no such
// lab" and "no os/ tree", 1 for a failed build and for anything short of full marks,
// 0 for full marks.
//
// ── THE THREE STEPS, AND WHY THE BUILD IS IN THE MIDDLE ────────────────────────
//
//	sboot-judge resolve   which rubric, and does it parse?   ← before a build is spent
//	<course build cmd>    the course's own business          ← this file's one subprocess
//	sboot-judge grade     boot, score, render, record
//
// The build stays here rather than moving into the engine because the CLI is the only
// place that can tell a build which never STARTED (no cargo on PATH — a broken
// install) from one that ran and failed (the learner's own compile error). That
// distinction is why `launchFailed` and `buildFailed` are separate facts on the run:
// neither is a verdict, and since 2026-08-23 neither is written to the practice
// record at all (ledger L2a/L2b — a build failure was reported to the learner as
// "practice run recorded (0/0)" and stored as one), but they are different things to
// say. On the submit path `--force` proceeds past neither: with no run there is nothing to send (G6980).
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The grader manifest a course.yaml did not override. These two are the Rust/QEMU
// shape every OS course uses; a course whose toolchain differs ships its own
// `grader:` block (the multi-language design) and it arrives with the spec.
// The artifact half of that pair now lives in the engine, which is what joins it to
// a path and therefore what must clamp it (sboot-judge grade, artifactPath).
const defaultBuildCmd = "cargo xtask build"

// jsonMode: `--json` promised a machine-readable stdout, so while it is set the
// engine's human verdict is captured rather than teed to the terminal and the
// build's stdout joins stderr. Set by the command dispatch before runGrader;
// package-level because this binary has no goroutines.
var jsonMode bool

// tasksMode asks the engine for the TASK LIST instead of the flat check list
// (docs/lab-page-v2.md §4; grader/tasks.go). Set by `sboot test` for a run that
// is not --checks and not --json; never by `sboot submit`, whose official verdict
// prints every row as it always did.
var tasksMode bool

// taskListing is what the engine wrote to --tasks-out: per-check states (pass /
// fail / absent) and the current task, read by the ladder counter and the hint
// target. Nil when the lab's bundle has no task list (or the engine is older than
// the flag); a run that printed the FLAT list (`--checks`, `sboot submit`) still has
// one, with flat set.
type taskListing struct {
	Current int               `json:"current"`
	States  map[string]string `json:"states"`
	Tasks   []taskRow         `json:"tasks"`
	// Lab is the whole-lab rows (`task = "lab"`, and a row whose task has no
	// ticking slot), the ones the list prints "waits for every task" while tasks
	// remain: never a row to offer as "failed in your last run" (D-12, G2851).
	Lab []string `json:"lab"`
	// flat: the terminal printed the flat list, not the task list (runGrader's
	// withTasks was false), so no task was shown. The listing still corrects the
	// ladder, but a bare `sboot hint` after a run that counted nothing must not call
	// the rows it offers "this task's checks" for a task the learner was never
	// shown (state.go setCountedNothing; fix round 1 of #333, G4687). Never read
	// from the engine's file: the CLI sets it.
	flat bool
}

// taskRow is one task of the listing: its own rows, or (`with` set) the partner
// whose rows tick it.
type taskRow struct {
	N      int      `json:"n"`
	State  string   `json:"state"`
	With   *int     `json:"with"`
	Checks []string `json:"checks"`
}

// runGrader builds the staged workspace and grades this lab against its PUBLISHED
// checks, returning everything the CLI needs to report and record the run.
//
// `runDir` is the STAGING ROOT (cache.go stageRun), not the learner's repo: it holds
// `labs/`, the build config, `build/`, and an `os` symlink to their real tree. The
// build command runs with that as its working directory, which is what the course's
// own build expects.
//
// `tierSpec` (possibly "") names the checks that consecutive local failures have
// escalated to Layer 2. The CLI owns that policy and the engine stays historyless —
// the same separation that lets the judge run next to untrusted code on the server.
//
// `captureOut` (possibly "") asks for the machine state of the boot to be written
// there as well, which is how `sboot submit` gets its evidence without a second
// build and a second boot (D3).
//
// `tree` is the learner's own name for their source tree (repo.tree; "" means
// the default `os`). Display-only: the judge's streams are rewritten from the
// staging spelling into the learner's (retree.go, F00-1), and nothing else
// reads it.
func runGrader(runDir, course, labID, tierSpec, captureOut, tree string) graderRun {
	return runGraderNonce(runDir, course, labID, tierSpec, captureOut, tree, "", nil)
}

// runGraderNonce is runGrader for `sboot submit`, which holds the run's NONCE —
// the token the platform issued on the submit preflight (kernel-in-rust CONTRACT
// §A.2; ledger `G977`). It is handed to the engine as `grade --nonce` ONLY when
// `resolve --grader` printed `nonce=1`: that line says the rubric boots with a
// nonce AND that this engine takes the flag, so no engine older than the channel
// is ever handed an argument it would refuse. With no nonce in hand (an older
// platform, a preflight that did not answer) the engine draws its own, and the
// platform refuses that upload by name — a run it did not issue the nonce for.
// `copied` is repo.copied: her source files as a staged copy got them, empty when `os` is a link.
func runGraderNonce(runDir, course, labID, tierSpec, captureOut, tree, nonce string, copied map[string][sha256.Size]byte) graderRun {
	makeTempFolder()
	run := graderRun{}

	// ── The engine ─────────────────────────────────────────────────────────────
	// Resolved once, up front: a missing or corrupt engine must be reported as a
	// grader that could not START, never as a lab that scored nothing.
	engine, err := judgeBinary(course)
	if err != nil {
		run.launchFailed = true
		run.launchErr = err
		return run
	}

	// ── Which rubric ───────────────────────────────────────────────────────────
	// The engine owns FindLab's prefix rule and the lab.toml parse, so that WHICH
	// rubric gets graded has exactly one implementation. It prints its own refusal
	// on stderr; exit 2 is a usage error, not a grade.
	//
	// `--grader` (2026-08-13) additionally asks for the lab's OWN build/artifact
	// (kernel-in-rust builds a different image per lab). An older cached engine rejects
	// the flag with exit 2, so on any exit failure the resolve is retried without
	// it: a real refusal (unknown lab, unreadable rubric) fails identically both
	// times and its message reaches the learner once, from the retry, while an
	// old engine's "unknown argument" complaint is swallowed with the first run.
	labDir, labGrader, err := resolveLab(engine, runDir, course, labID, tree)
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			run.launchFailed = true
			run.launchErr = err
			return run
		}
		run.exitCode = ee.ExitCode()
		// The engine REFUSED before a build was spent: unknown lab, unreadable
		// rubric, or (since wave 2) a tree that runs code while it compiles. It
		// has said why on stderr; what is recorded here is that the last local
		// run in this stage was a refusal, so `sboot hint` answers THIS run
		// instead of repeating the reason of the one before it (G238).
		run.engineRefused = true
		// A Cargo.toml cargo itself rejects is refused HERE (B73: resolve asks cargo
		// which crates the course build compiles), in cargo's own words. That is
		// the learner's build, so it is recorded as one (G4098, sboot-v0.25.0): the
		// run stays a refusal (exit 2, no verdict), and `sboot hint` answers it with
		// the build ladder over cargo's lines. The ENGINE says which refusal it is,
		// on resolve's stdout (`refused=cargo-manifest`, decision B162); no sentence
		// of the engine's is read. An engine without the record (one cached before
		// it) leaves the run `engine`, as 0.24.0 records it.
		var rr *resolveRefusal
		if errors.As(err, &rr) && rr.refused() == refusedCargoManifest {
			run.cargoRejected = true
			run.buildOut = stripANSI(retreeText(quotedLines(rr.stderr), runDir, tree))
		} else if rr != nil {
			run.refusedManifests = manifestLines(retreeText(rr.stderr, runDir, tree), treeOr(tree))
		}
		return run
	}
	if labDir == "" {
		run.launchFailed = true
		run.launchErr = fmt.Errorf("%s resolve printed no lab directory", filepath.Base(engine))
		return run
	}

	// ── The emulator (QA WK2-C-2, G1451) ───────────────────────────────────────
	// A lab that boots needs QEMU on this machine, and the engine cannot say so: it
	// prints `capture: could not start …`, scores the blank capture (every runtime
	// row "your kernel never ran"), and the run was recorded as a practice score
	// against the learner's kernel. Asked here, before a build is spent, and
	// reported as the grader that could not START — the same path, words and
	// `sboot hint` note as a missing cargo — so nothing is scored or recorded.
	if emu := missingEmulator(runDir, labDir); emu != "" {
		run.launchFailed = true
		run.launchErr = &exec.Error{Name: emu, Err: exec.ErrNotFound}
		return run
	}
	// And a place for its files and its socket (G7174, G7992): without one QEMU ends before
	// the kernel, and the engine can score that as a kernel that never ran. The same stop.
	if err := tempFolderStop(runDir, labDir); err != nil {
		run.launchFailed = true
		run.launchErr = err
		return run
	}

	// (The old `── grading <lab>` line moved up a level: the caller prints
	// `grading <stage> — "<title>"` BEFORE the spec fetch, so the defaulted stage
	// is visible even while the network is being asked which rubric this is.)

	// ── Build (the one subprocess this file owns, and the course's own) ────────
	// Precedence: the LAB's own build command (lab.toml, via resolve --grader),
	// then the course-level manifest (course.yaml `grader:`), then the compiled-in
	// Rust/QEMU default. Same rule for the artifact below. NO SHELL either way —
	// argv is strings.Fields, and the command comes only from server-side content
	// we author, never from anything a learner writes.
	gm := courseGrader(course)
	buildCmd := labGrader.build
	if buildCmd == "" {
		buildCmd = gm.Build
	}
	build := argv(buildCmd, defaultBuildCmd)
	cmd := exec.Command(build[0], build[1:]...)
	cmd.Dir = runDir
	// TEED, since 2026-09-02 — and this reverses the paragraph that stood here.
	//
	// It used to be INHERITED, with the reasoning kept below because it is still
	// true about what it costs: filtering or recording means a Go writer, a Go
	// writer means a pipe, and a pipe means cargo sees no TTY, so the animated
	// progress line goes (colour is bought back a few lines down, for cargo, when
	// our own stderr is a terminal). What changed is the other side of the trade.
	// Three fresh machines in the 2026-09-02 review round met a build that died in
	// LINKER output — the machine's failure, not the learner's — and every rung of
	// the ladder was blind to it, because the only copy of that text was on a
	// screen nobody had recorded. A progress animation is worth less than an answer
	// to the first failure a learner ever hits (ledger G140/G141).
	//
	// Two things the tee buys at once: the text reaches state.json (bounded, head
	// and tail — buildlog.go) so `sboot hint` can classify it, and the stream now
	// goes through the F00-1 display filter, so cargo's "Compiling lantern v0.1.0
	// (<run>/os/lantern)" status line finally spells the learner's own tree like
	// every other line they read. (rustc's own diagnostics were always
	// workspace-relative, so compile errors never carried the staging spelling;
	// only cargo's status parenthetical did.)
	//
	// The capture sits BEFORE the filter: display is rewritten, the record keeps
	// the raw bytes, which is retree.go's rule for every non-display channel.
	// (Under --json, stdout belongs to the verdict object, so the build's stdout
	// joins the messaging on stderr.)
	buildLog := newHeadTailCapture()
	buildLog.notCargo = !isCargo(build[0])
	download := &markerWatch{} // stderr only (buildlog.go downloadFailedMarker)
	bOut, bErr, flushBuild := retreeStreams(runDir, tree)
	// BOTH streams are teed, not stderr alone. cargo puts its diagnostics on
	// stderr, but this code path is course-agnostic — a `make`-based course
	// (kernel-in-c) or any wrapper script may report on stdout, and a classifier
	// that cannot see the failure text is worth nothing on exactly the course we
	// could not test it on. One capture, so the record interleaves the way the
	// terminal did.
	cmd.Stdout = io.MultiWriter(bOut, buildLog)
	cmd.Stderr = io.MultiWriter(bErr, buildLog, download)
	cmd.Stdin = os.Stdin
	if jsonMode {
		cmd.Stdout = io.MultiWriter(bErr, buildLog)
	}
	// Colour, given back where it was lost. cargo decides by looking at the stream
	// it was handed, and it has just been handed a pipe — so when OUR stderr is a
	// terminal and the learner has not opted out (--no-color, NO_COLOR, TERM=dumb),
	// we say so on its behalf. Only for cargo, only when the learner set nothing
	// themselves, and never in a way that reaches the record: stripANSI runs before
	// anything is stored.
	cmd.Env = buildEnv()
	if colorEnabled(os.Stderr) && isCargo(build[0]) && os.Getenv("CARGO_TERM_COLOR") == "" {
		cmd.Env = append(cmd.Env, "CARGO_TERM_COLOR=always")
	}
	// R2-4 (round-2 dogfood 2026-08-25): OUR OWN banner opens the build, so the
	// stream's first line is never cargo's. The paragraph above stands — the
	// inherited stream is deliberately unfiltered, and cargo's "Compiling …
	// (<staged path>)" status was therefore the FIRST output a brand-new learner
	// ever read (lab 00, first `sboot test`), staged `os/` spelling and all. A
	// preface costs no pipe and no TTY: one line, printed before the child owns
	// the terminal, naming what is happening in the course's own tree spelling
	// (retreeText — a no-op for os-tree courses, so their bytes are unchanged
	// beyond this line's addition).
	fmt.Fprintf(os.Stderr, "── build: `%s` — your toolchain's own output follows\n",
		retreeText(strings.Join(build, " "), runDir, tree))
	if captureOut != "" {
		// Through a link, now: after resolve, which puts the course's own files back in her folder. Of a
		// copy, as it was made: resolve writes nothing in one, and its disk need not keep her names apart
		// (extra.rs and Extra.rs, G8021), so what stands there now is not compared with her folder.
		if run.sources = copied; len(copied) == 0 {
			run.sources = sourceSums(filepath.Join(runDir, stagedTree))
		}
	}
	err = cmd.Run()
	flushBuild()
	// What the build said, bounded and colour-stripped, on EVERY path: a build that
	// failed is why it exists, and one that succeeded overwrites the note from the
	// last one that did not.
	run.buildOut = stripANSI(buildLog.text())
	if buildLog.notCargo && err != nil {
		script, _ := os.ReadFile(filepath.Join(runDir, stagedTree, "tools", "toolchain.sh"))
		run.buildOut = noteFailedClang(hostOS, run.buildOut, string(script))
	}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			// The build command could not be STARTED (no cargo on PATH). Different
			// from a build that ran and failed: another thing to say, and another exit
			// code from submit without --force. Reported by the caller, not here.
			run.launchFailed = true
			run.launchErr = err
			return run
		}
		// The build RAN and failed — the learner's own compile error, or a tool it
		// could not launch, either way already printed above by the build itself.
		// Recorded as a fact on the run rather than left for a caller to infer from
		// its shape: nothing was scored, so this is not a 0/0 practice result
		// (ledger L2a/L2b) and `sboot hint` answers it as a build (L28).
		//
		// Unless the build's own output says the MACHINE has no linker (D-LINUX-4 /
		// D-MACOS-4, 2026-09-13): "fix the errors above" is the wrong framing for a
		// learner who has written no code, and the right answer was one command
		// away in `sboot hint`. The classifier already fired there; it fires here
		// too, inline, so the most fragile moment of lab 00 costs one command fewer.
		//
		// And unless the course's build tool said, by its marker line, that a download
		// failed (sprint 23 #348). Asked first: it is the tool's own statement, where
		// the linker is recognised from text.
		if run.downloadFailed = download.found(); run.downloadFailed {
			fmt.Fprintln(os.Stderr, "\n"+downloadStopped())
		} else if tools := missingCTools(hostOS, run.buildOut); buildLog.notCargo && len(tools) > 0 {
			run.missingTools = tools
			fmt.Fprintf(os.Stderr, "\nBUILD FAILED — not your code: the build did not find %s on this machine, so nothing was scored.\n", strings.Join(tools, " or "))
			for _, l := range cInstallHint(tools) {
				fmt.Fprintln(os.Stderr, "  "+l)
			}
			fmt.Fprintf(os.Stderr, "  then `sboot test %s` again.\n", labID)
		} else if clang := failedClang(run.buildOut); buildLog.notCargo && clang != "" {
			run.clangFailed = true
			fmt.Fprintf(os.Stderr, "\n"+clangFailedRun+"\n", clang)
			for _, l := range clangFailedLines(clang) {
				fmt.Fprintln(os.Stderr, "  "+l)
			}
			fmt.Fprintf(os.Stderr, "  Then run `sboot test %s` again.\n", labID)
		} else if missingLinker(hostOS, run.buildOut) {
			fmt.Fprintln(os.Stderr, "\nBUILD FAILED — not your code: this machine has no linker, so nothing was scored.")
			for _, l := range linkerHint(hostOS) {
				fmt.Fprintln(os.Stderr, "  "+l)
			}
			fmt.Fprintf(os.Stderr, "  then `sboot test %s` again.\n", labID)
		} else {
			fmt.Fprintln(os.Stderr, "\nBUILD FAILED — fix the errors above and try again.")
		}
		run.buildFailed = true
		run.exitCode = 1
		return run
	}

	// ── Judge ──────────────────────────────────────────────────────────────────
	// The structured verdict travels in a FILE, not on stdout: stdout is the
	// learner's own reading material, which is teed to the terminal and to the
	// practice record. Written into the staging root's build/ — scratch that already
	// exists, is already gitignored in every course, and is per repo, so two
	// concurrent runs of different repos cannot collide.
	protocolPath := filepath.Join(runDir, "build", "verdict.lbx")
	if err := os.MkdirAll(filepath.Dir(protocolPath), 0o755); err != nil {
		run.launchFailed = true
		run.launchErr = err
		return run
	}
	// Removed first so a stale verdict from a previous run can never be read back as
	// this one's. That is the failure this file is most exposed to: an engine that
	// dies before writing would otherwise report the LAST run's score as if it were
	// now's, which is a wrong number rather than an error.
	_ = os.Remove(protocolPath)

	// The resolved artifact travels on the command line even though `grade` would
	// fall back to the lab.toml value on its own — passing it keeps the CLI's idea
	// and the engine's idea visibly the same value, resolved by one rule.
	artifact := labGrader.artifact
	if artifact == "" {
		artifact = gm.Artifact
	}
	args := []string{"grade", "--root", runDir, "--lab-dir", labDir, "--protocol", protocolPath}
	if artifact != "" {
		args = append(args, "--artifact", artifact)
	}
	if tierSpec != "" {
		args = append(args, "--tier", tierSpec)
	}
	if captureOut != "" {
		args = append(args, "--capture-out", captureOut)
	}
	if nonce != "" && labGrader.nonce {
		args = append(args, "--nonce", nonce)
	}
	// THE TASK LIST, WHEN THE LAB HAS ONE. The bundle of a converted lab carries
	// tasks.json (grader/tasks.go); only then is the engine asked, so a bare
	// `sboot test` on an unconverted lab sends the argv it always sent. An engine
	// older than the flag exits 2 on it — the same handshake as resolve's
	// `--grader` — and the run is retried once without, printing the flat list.
	// The LISTING is asked for whenever the bundle has one (`--tasks-out`), on
	// `sboot submit` as much as on `sboot test`: it is what keeps the ladder honest
	// about not-started tasks (state.go recordListed) on both paths. The printed
	// task list (`--tasks`) is `sboot test`'s alone; submit prints the flat list.
	tasksOut := ""
	base := len(args)
	hasListing := fileExists(filepath.Join(labDir, "tasks.json"))
	withTasks := tasksMode && hasListing
	if hasListing {
		tasksOut = filepath.Join(runDir, "build", "tasks.json")
		_ = os.Remove(tasksOut)
		args = append(args, "--tasks-out", tasksOut)
		if withTasks {
			args = append(args, "--tasks")
		}
	}

	// The judge's streams go through the F00-1 display filter (retree.go): what
	// the engine prints — its `── running` banners and the [[run]] output teed
	// through it — spells the tree by its STAGED name, and the terminal is the
	// learner's. The `captured` copy stays RAW on purpose: it feeds parseVerdict
	// and the practice record, which must keep what actually ran.
	judgeOut, judgeErr, flushRetree := retreeStreams(runDir, tree)
	var captured bytes.Buffer
	var capturedErr headBuffer
	runJudge := func(args []string) error {
		captured.Reset()
		capturedErr.Reset()
		judge := exec.Command(engine, args...)
		judge.Dir = runDir
		judge.Stdout = io.MultiWriter(judgeOut, &captured)
		if jsonMode {
			judge.Stdout = &captured // stdout is reserved for the JSON verdict
		}
		// stderr streams LIVE (the course's runs go through it). Only when the
		// listing flags are on the argv is its HEAD also kept — a few KiB, enough
		// for the one line an older engine prints before grading anything — so an
		// unconverted course's chatty suite is never buffered.
		judge.Stderr = judgeErr
		if hasListing {
			judge.Stderr = io.MultiWriter(judgeErr, &capturedErr)
		}
		return judge.Run()
	}
	err = runJudge(args)
	if hasListing {
		var ee *exec.ExitError
		// Only an engine that does not know the flags is retried — it says so, in
		// the one line it prints before grading anything (no verdict file; the
		// first unknown flag it meets is `--tasks-out`, or `--tasks`). Any other
		// exit 2 is a refusal the new engine meant, printed once.
		if errors.As(err, &ee) && ee.ExitCode() == 2 && !fileExists(protocolPath) &&
			strings.Contains(capturedErr.String(), "unknown argument '--tasks") {
			hasListing, withTasks = false, false
			err = runJudge(args[:base])
		}
	}
	flushRetree()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			run.launchFailed = true
			run.launchErr = err
			return run
		}
		run.exitCode = ee.ExitCode()
	}
	// 2 and above is the engine REFUSING (no os/ tree, an unwritable verdict file,
	// or a course-owned run that will not compile a tree it does not trust):
	// it has already said why on stderr, and there is no verdict to read. 0 and 1 are
	// grades, and a grade without a protocol file is the failure handled below.
	if run.exitCode >= 2 {
		run.engineRefused = true
		return run
	}

	protocol, readErr := os.ReadFile(protocolPath)
	if readErr != nil {
		// The engine ran and produced no verdict — it crashed, was killed, or could
		// not write. There is nothing to record, and recording it as 0/0 is precisely
		// the lie L2a is about, so this is a launch failure: no verdict, not a score.
		run.launchFailed = true
		run.launchErr = fmt.Errorf("the grading engine produced no verdict (%v)", readErr)
		return run
	}
	_ = os.Remove(protocolPath)
	run.checks, run.score, run.max, run.verdict = parseVerdict(string(protocol))
	if !run.verdict {
		// A protocol file with no LBX_SCORE record in it: the engine was killed
		// mid-write, or wrote something this binary cannot read. Same answer as an
		// unreadable file — no verdict, so nothing is recorded (ledger L2a).
		run.launchFailed = true
		run.launchErr = fmt.Errorf("the grading engine produced an unreadable verdict")
		return run
	}
	run.passed = run.exitCode == 0 && run.max > 0 && run.score == run.max

	// Keep just the verdict lines as the recorded detail. Guidance is deliberately
	// NOT recorded: it is derived from this run's output, useful in the terminal,
	// and noise in a stored practice record.
	var lines []string
	for _, l := range strings.Split(captured.String(), "\n") {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[PASS]") || strings.HasPrefix(t, "[FAIL]") || strings.HasPrefix(t, "score:") {
			lines = append(lines, t)
		}
	}
	run.detail = strings.Join(lines, "\n")
	if withTasks {
		// The task list printed no per-check lines, so the record is built from
		// the verdict itself — the same rows, in the same spelling the flat list
		// prints (`[PASS] <desc> (<N> pt)`, then `score:`), so a server reading
		// detail by line sees exactly what every earlier binary sent.
		run.detail = detailFromChecks(run.checks, run.score, run.max)
	}
	if hasListing {
		if b, readErr := os.ReadFile(tasksOut); readErr == nil {
			var tl taskListing
			if json.Unmarshal(b, &tl) == nil {
				tl.flat = !withTasks
				run.tasks = &tl
				markAbsent(run.checks, &tl)
			}
		}
		_ = os.Remove(tasksOut)
	}
	return run
}

// markAbsent marks each row the listing read as `absent` — its test does not
// exist yet — on the check itself: the practice report leaves it out, so the page
// shows it as not run rather than as failed, which is what the terminal just said
// about it. One function, so a test that records a real engine run (the kir
// recordings, harness/hint_rungs_test.go) marks it the way `sboot test` does.
func markAbsent(checks []localCheck, tl *taskListing) {
	for i := range checks {
		if tl.States[checks[i].id] == "absent" {
			checks[i].absent = true
		}
	}
}

// headBuffer keeps the FIRST headBufferCap bytes written to it and drops the rest:
// the handshake above needs one early stderr line, never a run's whole stream.
type headBuffer struct{ buf []byte }

const headBufferCap = 8 << 10

// Write ALWAYS reports the whole slice consumed: it sits inside an io.MultiWriter
// on the engine's stderr, and a short count there is io.ErrShortWrite — os/exec
// stops copying, the pipe closes, and the engine dies of SIGPIPE on its next
// write, before any verdict (the second review, 2026-10-01: every converted-lab
// run past 8 KiB of stderr).
func (b *headBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if room := headBufferCap - len(b.buf); room > 0 {
		if len(p) > room {
			p = p[:room]
		}
		b.buf = append(b.buf, p...)
	}
	return n, nil
}

func (b *headBuffer) Reset()         { b.buf = b.buf[:0] }
func (b *headBuffer) String() string { return string(b.buf) }

// detailFromChecks spells a verdict the way the engine's flat list prints it.
func detailFromChecks(checks []localCheck, score, max int) string {
	var lines []string
	for _, c := range checks {
		v := "FAIL"
		if c.pass {
			v = "PASS"
		}
		lines = append(lines, fmt.Sprintf("[%s] %s (%d pt)", v, c.desc, c.points))
	}
	lines = append(lines, fmt.Sprintf("score: %d/%d", score, max))
	return strings.Join(lines, "\n")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// labGraderManifest is what `resolve --grader` reported about the lab itself:
// its own build command and artifact path, both possibly empty ("use the course
// default"). See grader/lab.go — the build command is split with strings.Fields,
// no shell.
type labGraderManifest struct {
	build    string
	artifact string
	// nonce: the engine printed `nonce=1` — the rubric boots with a nonce and the
	// engine takes `grade --nonce` (2026-10-16). False from every older engine.
	nonce bool
}

// resolveLab runs `sboot-judge resolve --grader` and parses the lab directory
// plus the lab's own grader manifest off its stdout:
//
//	<lab dir>
//	build=<cmd or empty>
//	artifact=<rel or empty>
//	nonce=<1|0>        (engines from 2026-10-16 on; absent before)
//
// An engine cached before the flag existed exits 2 on it, so ANY exit failure is
// retried once without the flag — course-level values then apply, which is
// exactly what that engine's rubrics could express. A genuine refusal (unknown
// lab, unreadable rubric) fails both runs; only the retry's stderr is shown, so
// the learner reads the real message exactly once and never the old engine's
// "unknown argument" complaint. A launch failure (the binary cannot start) is
// not retried: the second run cannot start either.
//
// On a refusal the retry's stdout is kept too (resolveRefusal.stdout): its only line
// may be `refused=<kind>` (B162, from engines after sboot-v0.24.0; today only
// `refused=cargo-manifest`), which runGrader reads by resolveRefusal.refused.
//
// What it prints is the engine's, through retreeStreams as a grade's streams are
// (G4159): a tree refusal names the learner's own folder (`game/…`), not the
// staged `os/…`, and an os course's bytes are untouched.
func resolveLab(engine, runDir, course, labID, tree string) (labDir string, lg labGraderManifest, err error) {
	base := []string{"resolve", "--root", runDir, "--lab", labID, "--course", course}

	var out, errBuf bytes.Buffer
	first := exec.Command(engine, append(base, "--grader")...)
	first.Stdout, first.Stderr = &out, &errBuf
	if runErr := first.Run(); runErr != nil {
		var ee *exec.ExitError
		if !errors.As(runErr, &ee) {
			return "", lg, runErr
		}
		out.Reset()
		_, stderr, flush := retreeStreams(runDir, tree)
		said := &headBuffer{}
		retry := exec.Command(engine, base...)
		retry.Stdout, retry.Stderr = &out, io.MultiWriter(stderr, said)
		runErr := retry.Run()
		flush()
		if runErr != nil {
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				return "", lg, &resolveRefusal{exit: ee, stdout: out.String(), stderr: said.String()}
			}
			return "", lg, runErr
		}
		return strings.TrimSpace(out.String()), lg, nil
	}
	// Success: forward anything resolve said on stderr (today: nothing).
	if errBuf.Len() > 0 {
		fmt.Fprint(os.Stderr, retreeText(errBuf.String(), runDir, tree))
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) > 0 {
		labDir = strings.TrimSpace(lines[0])
	}
	for _, l := range lines[1:] {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "build="):
			lg.build = strings.TrimSpace(strings.TrimPrefix(l, "build="))
		case strings.HasPrefix(l, "artifact="):
			lg.artifact = strings.TrimSpace(strings.TrimPrefix(l, "artifact="))
		case l == "nonce=1":
			lg.nonce = true
		}
		// Unknown lines are ignored on purpose: the record list is append-only,
		// and a CLI on a learner's machine must keep parsing a newer engine's
		// output (the same rule as parseVerdict).
	}
	return labDir, lg, nil
}

// resolveRefusal is the engine's refusal at resolve: its exit (errors.As still finds
// the *exec.ExitError), what it wrote on stdout (its record, refused), and what it said
// on stderr, as the engine wrote it (its first headBufferCap bytes).
type resolveRefusal struct {
	exit   *exec.ExitError
	stdout string
	stderr string
}

func (e *resolveRefusal) Error() string { return e.exit.Error() }
func (e *resolveRefusal) Unwrap() error { return e.exit }

// refusedCargoManifest is the value of resolve's `refused=` record that says cargo
// itself rejected the project's manifests when the engine asked it which crates the
// course build compiles: the learner's build (G4098; grader/cmd/sboot-judge
// refusedCargoManifest). PERMANENT from sboot-v0.25.0 (the CLI release policy §6).
const refusedCargoManifest = "cargo-manifest"

// refused is the value of the refusal's `refused=` record on resolve's stdout, the
// same key=value style as `build=` and `artifact=` (resolveLab), "" when there is
// none: an engine from before the record, or a refusal it has no word for. The
// first record counts. The value list is append-only, and a value this binary does
// not know is ignored by its reader (runGrader keeps the run `engine`).
func (e *resolveRefusal) refused() string {
	for _, l := range strings.Split(e.stdout, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "refused="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// quotedLines is what a refusal quotes, dedented: the first run of lines the engine
// indents by two spaces (grader/cargograph.go RenderGraphFailure quotes cargo's own
// lines that way), for the build ladder to read as build output. Best effort, and
// no sentence is matched: a refusal with no such lines is kept whole, and the run is
// recorded as `build` all the same (the record decided that, not this shape).
func quotedLines(stderr string) string {
	var quoted []string
	for _, l := range strings.Split(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(l, "  ") {
			quoted = append(quoted, strings.TrimPrefix(l, "  "))
		} else if len(quoted) > 0 {
			break
		}
	}
	if len(quoted) == 0 {
		return stderr
	}
	return strings.Join(quoted, "\n") + "\n"
}

// manifestLinesMax and manifestLineMax bound what is kept of a refusal.
const manifestLinesMax, manifestLineMax = 3, 300

// manifestLines is the lines of a refusal that name a Cargo.toml in a folder of the
// learner's folder: `runtime/play/Cargo.toml`. Never the root one, `runtime/Cargo.toml`: it is
// the course's, not a file she added, and it is what is named after she moved her project out
// and left its name in `members`. The path is all that is looked for, never the engine's words,
// which a later engine may change; it ends before a backtick, where an entry is quoted.
func manifestLines(stderr, tree string) string {
	names := regexp.MustCompile(regexp.QuoteMeta(tree) + "[/\\\\][^\n`]*[/\\\\]Cargo\\.toml")
	var kept []string
	for _, l := range strings.Split(stripANSI(stderr), "\n") {
		if l = oneLine(l, manifestLineMax); names.MatchString(l) && len(kept) < manifestLinesMax {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}

// courseOwnedRun reports whether the lab has a `[[run]]` with `course_owned = true`: the
// labs whose project the engine reads whole, every Cargo.toml in it (grader HasCourseOwnedRun).
// Read from the published lab.toml in the cache, as the course chain writes it; a file that
// cannot be read is no such lab. The top-level `course_owned = [...]` list is something else.
func courseOwnedRun(run, stage string) bool {
	b, err := os.ReadFile(filepath.Join(run, "labs", stage, "lab.toml"))
	if err != nil {
		return false
	}
	inRun := false
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			inRun = strings.HasPrefix(l, "[[run]]")
		} else if k, v, ok := strings.Cut(l, "="); ok && inRun && strings.TrimSpace(k) == "course_owned" {
			v, _, _ = strings.Cut(v, "#")
			if strings.TrimSpace(v) == "true" {
				return true
			}
		}
	}
	return false
}

// trailLab reports whether the lab says `trail = true`: `sboot test`, too, boots what the engine builds
// from the upload's list of her files, and that list holds no link (grader/sealedbuild.go Lab.Seals).
// Read as courseOwnedRun reads its key, from the lines before the first table; a file that cannot be
// read is no such lab.
func trailLab(run, stage string) bool {
	b, err := os.ReadFile(filepath.Join(run, "labs", stage, "lab.toml"))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "[") {
			return false
		}
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "trail" {
			v, _, _ = strings.Cut(v, "#")
			return strings.TrimSpace(v) == "true"
		}
	}
	return false
}

// emulatorBinary is the program the engine boots a lab's image in
// (grader/qemu.go's qemuBinary; the same name every booted course installs).
const emulatorBinary = "qemu-system-x86_64"

// runtimeKindRe matches a lab.toml check whose evidence is the BOOT — the kinds
// grader/lab.go (*Check).IsRuntime lists (TestRuntimeKindsMatchTheEngine holds the
// two lists together). The CLI carries no TOML parser (harness/go.mod has no
// requires), so it reads the spellings of the key a course chain could plausibly
// emit, not every one TOML allows (G1471): at a line's start, indented or not;
// inside an inline table (`checks = [{ id = "a", kind = "serial" }]`, after `{`
// or `,`); bare or quoted
// (`"kind"`, `'kind'`); the value in a basic, literal or multi-line string. The
// kind must close its string, so `"serialx"` is not `serial`. Its one false
// reading — the same text inside some other string, after a comma — would stop a
// QEMU-less run of a lab that does not boot, loudly, never grade a blank capture.
// NOT read: an escape in the key or the value (`"\u006bind" = "serial"`,
// `kind = "s\u0065rial"`) — legal TOML the engine parses as a runtime row, which
// the CLI would let through to grade without QEMU (its runtime rows scoring 0,
// not stopped). No course chain emits one.
var runtimeKindRe = regexp.MustCompile(`(?m)(?:^|[{,])[ \t]*(?:kind|"kind"|'kind')[ \t]*=[ \t]*(?:"""|'''|"|')(serial|vga|fb|ktap)(?:"""|'''|"|')`)

// runTableRe matches a lab.toml `[[run]]` table: a lab whose evidence is the
// output of commands it declares (the `capture: cmd` courses), never a boot. Every
// spelling, as runtimeKindRe's (G1471): `[[run]]`, `[[ run ]]`, `[["run"]]`, and
// the inline array `run = [{ … }]` (a check's own `run = "name"` is a string, not
// an array, and is not matched).
var runTableRe = regexp.MustCompile(`(?m)^[ \t]*(?:\[\[[ \t]*(?:run|"run"|'run')[ \t]*\]\]|(?:run|"run"|'run')[ \t]*=[ \t]*\[)`)

// missingEmulator names the emulator when a row of this lab NEEDS the boot and
// this machine cannot start one, else "": a runtime row (the engine's NeedsRun)
// in a lab with no `[[run]]` table (whose evidence is commands, never a boot).
//
// Not the engine's whole boot rule (grader/cmd/sboot-judge/grade.go: `needRun :=
// (lab.NeedsRun() || captureOut != "") && !hasRuns`). Its capture term makes
// `sboot submit` boot even an all-`static` lab, for the private rubric's sake —
// but with no emulator that boot only fails to start, and the engine grades the
// static rows and uploads as it always has (TL delta read 2026-10-22: copying the
// term refused every static-lab submit on a QEMU-less machine, CI's among them).
// So the question is whether a row reads the capture, not whether the engine
// tries to make one. TestEmulatorStopIsARowThatReadsTheBoot holds that against
// the real engine. A lab.toml it cannot read is left to the engine, which grades
// exactly as it did before.
func missingEmulator(runDir, labDir string) string {
	if !readsTheBoot(runDir, labDir) {
		return ""
	}
	if _, err := exec.LookPath(emulatorBinary); err != nil {
		return emulatorBinary
	}
	return ""
}

// readsTheBoot is that question alone: a runtime row, and no `[[run]]` table.
func readsTheBoot(runDir, labDir string) bool {
	if !filepath.IsAbs(labDir) {
		labDir = filepath.Join(runDir, labDir)
	}
	b, err := os.ReadFile(filepath.Join(labDir, "lab.toml"))
	return err == nil && runtimeKindRe.Match(b) && !runTableRe.Match(b)
}

// isCargo reports whether a build command is cargo — the one place this file
// knows about a specific toolchain, and it decides nothing but colour.
func isCargo(cmd string) bool {
	base := filepath.Base(cmd)
	return base == "cargo" || base == "cargo.exe"
}

// argv splits a command string into argv — whitespace, no shell, no quoting — falling
// back to `def` when the manifest says nothing. The rule that makes it safe to
// execute: commands come only from server-side config, never from anything a
// learner writes.
func argv(cmd, def string) []string {
	if f := strings.Fields(cmd); len(f) > 0 {
		return f
	}
	return strings.Fields(def)
}
