package main

// `sboot run [<lab>]`: boot the learner's own kernel for them, not for the grader
// (sprint 12 #188, sboot-v0.25.0; docs/sboot-run-2026-11-17.md, ruled 2026-11-17).
//
// WHAT IT IS: the lab's spec-manifest row carries a `run` command (course.yaml
// `run.labs`, Option 2 B); this stages a run dir the way `sboot test` does — the same
// spec fetch, WSL2 stop, engine bundle and `os` symlink — has the engine put any
// missing course-owned file back (its `resolve`, the restore a grade runs), and then
// executes that command there with this terminal. Everything the learner sees after
// that is the course's: kernel-in-rust's xtask (`run-lab`, runlab.rs) bridges the
// terminal to the guest, or saves a screen lab's picture.
//
// WHAT IT NEVER DOES (the doc's NEVER list, pinned by G2820): grade, upload, or make
// a request beyond the spec fetch and the question whether a plan holds this lab shut
// (planStops, since B216); write state.json (no ladder step, no score, no
// "current lab" sync); read or print the rubric. So the bare verb's default lab is
// taken from what this machine already knows — the cached lab list and the cached
// progress — and never fetched.
//
// ITS OWN RUN DIR (open question 3, class A): `<work>/<repoKey>-run` beside the
// test's `<repoKey>`, so a run and a `sboot test` never share an image or a serial
// log, and neither has to refuse while the other runs (runlock.go locks each by itself); the kernel's `os/target` is
// one dir through the `os` symlink, and cargo's own lock on it serialises the builds.
//
// A VALUE THAT NAMES THE ENGINE (sprint 19 #293, kernel-in-c engine change 2; the
// doc's "Extended" note): a `run.labs` value whose first word is engineToken is not a
// host command. The CLI runs the lab's build itself, as `sboot test` does, and then
// the cached, sha-verified engine (judgeBinary — never a `sboot-judge` found on PATH)
// with the value's other words and `--root`, `--lab`, `--artifact`; the engine boots
// the image on its own QEMU line (grader/personrun.go). That is how a course with no
// xtask (kernel-in-c) gets `sboot run`; kernel-in-rust's values are host commands and
// run exactly as before. `sboot debug` takes the same route when the manifest's
// `debug` value names the engine (main.go runDebug).
//
// EXIT CODES (cli-releases.md §0, the ruling's amendment 1): 0 = Ctrl-], the guest
// stopping by itself, or a screen lab's completed picture; 2 = nothing booted, or
// the run broke — and every refusal before the boot. Never 1 or 3. A signal ends the
// run (forwarded to the course's command, which stops QEMU and restores the
// terminal) with 128+n, which promises nothing.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

// engineToken is the first word of a manifest `run` or `debug` value that names
// the grading engine instead of a host command. It is replaced by the engine's
// cached path, so a value that names it can never exec a `sboot-judge` from PATH.
const engineToken = "sboot-judge"

// engineArgv is a value that names the engine as the argv that runs it: the
// engine's path in place of the token, then the value's other words. ok=false: the
// value is a host command (or empty), run as it always was.
func engineArgv(value, engine string) (args []string, ok bool) {
	f := strings.Fields(value)
	if len(f) == 0 || f[0] != engineToken {
		return nil, false
	}
	return append([]string{engine}, f[1:]...), true
}

// namesEngine: the value's first word is engineToken.
func namesEngine(value string) bool {
	_, ok := engineArgv(value, engineToken)
	return ok
}

// runRefusalFallback is the refusal for a lab with no run key when the course's
// manifest carries none of its own (a course with no `run:` block). The course's
// own line wins (§0's wording rule: the server words what the server decides).
const runRefusalFallback = "sboot: %s has nothing for `sboot run` to boot — `sboot test %s` builds it and checks it."

func runRun(r repo, stageArg string) int {
	stage := stageArg
	if stage != "" {
		if stageRe.FindString(stage) == "" {
			fmt.Fprintf(os.Stderr, "sboot: stage %q must start with its lab number (e.g. 01-boot)\n", stage)
			return 2
		}
		stage, _ = resolveStageArg(r.course, stage)
	} else {
		var code int
		if stage, code = runDefaultStage(r.course); stage == "" {
			return code
		}
	}

	// prepare's first half: the spec fetch, the WSL2 stop and the plan's.
	s, err := ensureSpec(r.course, stage)
	if hostOS == "windows" && wsl2Stops(courseWindowsMode(r.course, loadState())) {
		reportWSL2(os.Stderr, r.course, "nothing was built")
		return 2
	}
	if planStops(r, stage, "run", err) {
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	// The run key, before anything is staged: a lab with nothing to run is told so
	// in the course's words (§0's wording rule) and costs no copy.
	m := s.cachedManifest()
	var l *specLab
	if m != nil {
		l = m.lab(stage)
	}
	if l == nil || strings.TrimSpace(l.Run) == "" {
		if m != nil && m.RunRefusal != "" {
			fmt.Fprintln(os.Stderr, "sboot: "+strings.ReplaceAll(m.RunRefusal, "{stage}", stage))
		} else {
			fmt.Fprintf(os.Stderr, runRefusalFallback+"\n", stage, stage)
		}
		return 2
	}
	// prepare's second half, into the run's own root.
	run, err := runWorkDir(s.course, r.dir)
	holdProject(run, err, "run")
	if !s.wholeLab(stage) || !s.materialised() { // a removal beside us took it while we waited
		if s, err = ensureSpec(r.course, stage); err != nil {
			fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
			return 2
		}
	}
	run, err = stageRunAt(s, r, run)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}

	noteRan(r.course, stage)
	if !toolchainHere(run) {
		return 2
	}
	// The engine's restore: a course-owned file the learner's tree lacks — the run
	// vehicle, on a tree from before it shipped — comes back from the engine bundle
	// with its own notice, exactly as before a grade (open question 1). A refusal
	// here (an unknown lab, a tree the guard stops) is the engine's own words.
	engine, err := judgeBinary(r.course)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	lg, code := resolveForBoot(r, run, engine, stage)
	if code != 0 {
		return code
	}
	if namesEngine(l.Run) {
		return bootThroughEngine(r, run, engine, stage, lg, l.Run, "run")
	}

	args := argv(l.Run, "")
	return runForeground(r, run, args)
}

// resolveForBoot is the engine's restore and the emulator check, before a boot:
// the lab's own build and artifact (resolve --grader), or the exit code of a
// refusal already printed.
func resolveForBoot(r repo, run, engine, stage string) (labGraderManifest, int) {
	labDir, lg, err := resolveLab(engine, run, r.course, stage, r.tree)
	if err != nil {
		if missingTool(err) != "" {
			reportGraderMissing(r, err)
			return lg, 2
		}
		fmt.Fprintf(os.Stderr, "sboot: nothing was booted (%v)\n", err)
		return lg, 2
	}
	if missingEmulator(run, labDir) != "" {
		reportGraderMissing(r, &exec.Error{Name: emulatorBinary, Err: exec.ErrNotFound})
		return lg, 2
	}
	return lg, 0
}

// bootThroughEngine is a `run` or `debug` value that names the engine: the lab's
// build (the rubric's, then the course's, as `sboot test` runs it), then the
// engine's own boot with this terminal — the engine path from judgeBinary, the
// value's words, the run dir, the lab and its artifact. verb is the learner's
// command, for the build's failure line.
func bootThroughEngine(r repo, run, engine, stage string, lg labGraderManifest, value, verb string) int {
	args, ok := engineArgv(value, engine)
	if !ok {
		fmt.Fprintln(os.Stderr, "sboot: this lab's run command is empty; nothing was booted.")
		return 2
	}
	if code := buildForBoot(r, run, stage, lg, verb); code != 0 {
		return code
	}
	artifact := lg.artifact
	if artifact == "" {
		artifact = courseGrader(r.course).Artifact
	}
	args = append(args, "--root", run, "--lab", stage)
	if artifact != "" {
		args = append(args, "--artifact", artifact)
	}
	return runForeground(r, run, args)
}

// buildForBoot runs the lab's build in the run dir as `sboot test` does — the same
// precedence, banner and tree spelling, no shell — and records nothing (the NEVER
// list: a run writes no state). 0, or 2 with the reason printed: a run that built
// nothing booted nothing.
func buildForBoot(r repo, run, stage string, lg labGraderManifest, verb string) int {
	buildCmd := lg.build
	if buildCmd == "" {
		buildCmd = courseGrader(r.course).Build
	}
	build := argv(buildCmd, defaultBuildCmd)
	cmd := exec.Command(build[0], build[1:]...)
	cmd.Dir = run
	bOut, bErr, flush := retreeStreams(run, r.tree)
	// stderr is teed for the download marker, as `sboot test` tees it, so the build
	// sees a pipe there and not the terminal (grade.go says what that costs).
	download := &markerWatch{}
	cmd.Stdout, cmd.Stderr, cmd.Stdin = bOut, io.MultiWriter(bErr, download), os.Stdin
	cmd.Env = buildEnv()
	if colorEnabled(os.Stderr) && isCargo(build[0]) && os.Getenv("CARGO_TERM_COLOR") == "" {
		cmd.Env = append(cmd.Env, "CARGO_TERM_COLOR=always")
	}
	fmt.Fprintf(os.Stderr, "── build: `%s` — your toolchain's own output follows\n",
		retreeText(strings.Join(build, " "), run, r.tree))
	err := cmd.Run()
	flush()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		if missingTool(err) != "" {
			reportGraderMissing(r, err)
		} else {
			fmt.Fprintf(os.Stderr, "sboot: the build could not start: %v\n", err)
		}
		return 2
	}
	if download.found() {
		fmt.Fprintln(os.Stderr, "\n"+downloadStopped()+"\n"+downloadRetryLine(verb, stage))
		return 2
	}
	fmt.Fprintf(os.Stderr, "\nBUILD FAILED — fix the errors above, then `sboot %s %s` again. Nothing was booted.\n", verb, stage)
	return 2
}

// runDefaultStage is the bare verb's lab, from what this machine already knows: the
// first live lab of the cached lab list that the cached progress does not show
// verified. No fetch and no save (the NEVER list) — so a machine that has never
// synced is asked to name the lab, and so is one at the frontier.
func runDefaultStage(course string) (string, int) {
	labs, _ := cachedLabsInfo(course)
	st := loadState()
	cs := st.Sync[course]
	if labs == nil || cs == nil {
		fmt.Fprintln(os.Stderr, "sboot: this machine has no record of which lab you are on — name it: `sboot run <stage>`.")
		return "", 2
	}
	for _, l := range labs {
		if _, done := cs.Verified[l.Stage]; !done && l.Live {
			fmt.Fprintf(os.Stderr, "%s\n", painter(os.Stderr)(ansiDim, fmt.Sprintf("# %s is your current lab; `sboot run <stage>` boots another", l.Stage)))
			return l.Stage, 0
		}
	}
	fmt.Fprintln(os.Stderr, "sboot: all live labs are verified — name the lab to boot: `sboot run <stage>`.")
	return "", 2
}

// runWorkDir is the run's own staging root, beside the test's (open question 3).
func runWorkDir(course, repoDir string) (string, error) {
	d, err := workDir(course, repoDir)
	if err != nil {
		return "", err
	}
	return d + "-run", nil
}

// runForeground executes the course's run command in the run dir with this
// terminal, and maps its end onto the verb's two codes. SIGINT, SIGTERM and SIGHUP
// are caught here and handed on, so the course's command — which owns QEMU and the
// terminal's mode — is the one that ends the run, and this process outlives it.
func runForeground(r repo, dir string, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "sboot: this lab's run command is empty; nothing was booted.")
		return 2
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = dir, buildEnv()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		if missingTool(err) != "" {
			reportGraderMissing(r, err)
		} else {
			fmt.Fprintf(os.Stderr, "sboot: could not start the run: %v\n", err)
		}
		return 2
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var got os.Signal
	for {
		select {
		case s := <-sigs:
			if got == nil {
				got = s
			}
			// A terminal's SIGINT/SIGHUP has already reached the course's command (one
			// foreground process group); this second copy is harmless, because runlab.rs's
			// handler only stores the signal's number, and the copy stores the same one.
			_ = cmd.Process.Signal(s)
		case err := <-done:
			if got != nil {
				if n, ok := got.(syscall.Signal); ok {
					return 128 + int(n)
				}
				return 2
			}
			if err == nil {
				return 0
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return 2
			}
			fmt.Fprintf(os.Stderr, "sboot: the run broke: %v\n", err)
			return 2
		}
	}
}
