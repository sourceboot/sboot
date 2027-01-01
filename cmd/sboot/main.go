// sboot — the learner's CLI. Two-tier grading (the content-protection rules):
//
//	sboot test [stage]    practice — builds locally, then execs the grading engine
//	                    (grade.go) against the published checks; fast,
//	                    recorded as a practice run, never completes a stage.
//	sboot submit [stage]  official — gates on a local run, then uploads that run's
//	                    capture and the os/ source tree; the platform judges the
//	                    capture against the full private rubric, inside the request
//	                    that carries it, and answers with the verdict. Since D8
//	                    nothing on our side builds or boots. Only a passing
//	                    submission completes.
//
// The stage is OPTIONAL since v0.4 (ux-plan §11.c): it defaults to the CURRENT
// lab — the first live stage the server has not verified (status.go currentLab)
// — and the defaulted choice is always printed. Bare `sboot` is the orientation
// screen (§11.b), `sboot help` is where usage moved, and status.go's file
// comment is the map of the orientation machinery.
//
// ── THE SUBMIT GATE (D3, the grading design) ──────────────────
//
//	build once → boot once → capture
//	judge locally (published checks) → instant feedback
//	  FAIL → stop. No submission is created, nothing is uploaded.
//	  PASS → upload that same capture; the server judges and owns the verdict.
//
// Three properties, and each one is a property of this ordering rather than of any
// single step:
//
//  1. NO DOUBLE WORK. One local run scores the boot AND drops the machine state of
//     that same boot (grade.go), so a submit costs what a `sboot test` costs plus an
//     upload. Before D3 the local capture was a SECOND build and a SECOND boot after
//     the upload.
//  2. test ⇒ submit, BY CONSTRUCTION on the client side. The bytes the server
//     judges are the bytes the local judge just judged — not a re-run that ought
//     to agree.
//  3. INSTANT FEEDBACK, LOCALLY FIRST. A failing run is answered by the grader in
//     the learner's own terminal, with the full guidance ladder, instead of by a
//     round trip. What the upload adds is the official record, and since 2026-08-03
//     it adds it in one request: the platform judges inline, so there is no queue
//     to wait behind and no verdict to poll for.
//
// The server does NOT build or boot (D8). What it still does independently is
// JUDGE, from the same compiled engine, which is what makes the cross-check in
// grader.ClientVerdict meaningful.
//
// ── TWO DIRECTORIES, ONE COMMAND (the workspace split, 2026-07-26) ──────────────
//
// A learner has a git repo (their code) and a cache (our tests + grading engine),
// and `sboot` is what keeps them from ever having to think about that. repo.go owns
// the first, cache.go owns the second, and `sboot where` prints both — see
// the workspace-split design "Resolved (2026-07-26): three homes".
package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Where the CLI talks to unless SBOOT_API_URL says otherwise.
//
// This MUST be a real deployment, not localhost. A released binary defaulting to
// localhost fails on a learner's very first command with "connection refused" — which
// is exactly what happened on 2026-07-27, on the first `sboot start` anyone ran. The
// override is for developers pointing at a local platform; the default is for the
// people who did not build this.
//
// Currently the Vercel deployment rather than sourceboot.com: the domain is not pointed
// at Vercel yet (plan.md M3). Move this to defaultSite in the same change that lands the
// domain — until then a "nicer" default would simply be wrong.
const defaultAPI = "https://sourceboot.com"
const defaultCourse = "os-rust"
const brandName = "SourceBoot"

// Where a learner writes when the CLI meets an answer it cannot read (Puneet,
// 2026-10-04: the channel is email). The SECOND spelling of platform/lib/brand.ts
// CONTACT_EMAIL — the CLI cannot import it — so platform/tests/contact.test.ts
// (ledger G571) fails if the two ever differ, or if any other harness file types an
// address at the site's domain. The reply window is deliberately NOT here: it is a
// promise, and a promise compiled into a binary cannot be corrected once installed.
const contactEmail = "feedback@sourceboot.com"

// Where the public site is, for anything a learner might READ later — chiefly the
// README `sboot start` writes into a repo they may publish. Deliberately not
// `defaultAPI`: a README that links to http://localhost:3000 is worse than no link.
const defaultSite = "https://sourceboot.com"

// Stamped by the release workflow (-ldflags "-X main.version=vX.Y.Z").
var version = "dev"

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// stageRe is the explicit-stage validation: an argument that names a stage must
// start with its lab number. It is also how `sboot hint` tells a stage argument
// from a check id (`serial.burst`) — stages always lead with digits, check ids
// never do.
var stageRe = regexp.MustCompile(`^\d+`)

// gradedArgs is one graded command's parsed invocation.
type gradedArgs struct {
	stage     string // "" until defaulted
	check     string // hint, explain
	defaulted bool   // the stage came from the current-lab rule, not the learner
	lastRun   bool   // ...and from this machine's last run that did not pass (resolveGradedStage)
	force     bool
	jsonOut   bool
	checks    bool // test: the flat per-check list, not the task list (lab page v2)
	yes       bool
	here      bool   // explain: answer in this terminal instead of opening the chat
	message   string // explain: the learner's own question
	dir       string // start: unpack here instead of the course's own default name
	name      string // repo: create this repo instead of the course's own default
}

// parseCommon walks a command's arguments: positionals in order, the flags the
// command declared, `--` ending options (POSIX), unknown flags refused with the
// help pointer. Returns the positionals.
func parseCommon(cmd string, args []string, maxPos int, opts *gradedArgs) []string {
	var pos []string
	terminated := false
	// Indexed rather than ranged since 2026-08-23: `--message <text>` is the one
	// flag here that takes a value, and a learner's question is the one thing that
	// must be spellable the way every other CLI spells it.
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case !terminated && a == "--":
			terminated = true
		case !terminated && (a == "--force" || a == "-f"):
			if cmd != "submit" && cmd != "upgrade" {
				usageError("--force only means something for `sboot submit` and `sboot upgrade`")
			}
			opts.force = true
		case !terminated && a == "--json":
			if cmd != "test" && cmd != "submit" {
				usageError("--json is not available on `sboot %s` (it is on `sboot`, test and submit)", cmd)
			}
			opts.jsonOut = true
		case !terminated && a == "--checks":
			// THE FULL PER-CHECK LIST (docs/lab-page-v2.md §4): a converted lab's
			// `sboot test` prints the task list; this asks for every check, one line
			// each, as every lab printed before 2026-09-30 and every unconverted lab
			// still does.
			if cmd != "test" {
				usageError("--checks only means something for `sboot test`")
			}
			opts.checks = true
		case !terminated && (a == "--yes" || a == "-y"):
			if cmd != "start" && cmd != "repo" && cmd != "reveal" {
				usageError("--yes only means something for `sboot start`, `sboot repo` and `sboot reveal`")
			}
			opts.yes = true
		case !terminated && a == "--here":
			if cmd != "explain" {
				usageError("--here only means something for `sboot explain`")
			}
			opts.here = true
		case !terminated && (a == "--message" || a == "-m" || strings.HasPrefix(a, "--message=")):
			if cmd != "explain" {
				usageError("--message only means something for `sboot explain`")
			}
			if v, found := strings.CutPrefix(a, "--message="); found {
				opts.message = v
				break
			}
			if i+1 >= len(args) {
				usageError("%s needs your question after it: `sboot explain --here -m \"why is this failing?\"`", a)
			}
			i++
			opts.message = args[i]
		case !terminated && (a == "--dir" || strings.HasPrefix(a, "--dir=")):
			// `sboot start` names the folder itself (`sourceboot-<course>` since
			// 2026-10-07, `<artifact>-sb` before), so a learner who wants another
			// name says so here.
			if cmd != "start" {
				usageError("--dir only means something for `sboot start`")
			}
			if v, found := strings.CutPrefix(a, "--dir="); found {
				opts.dir = v
				break
			}
			if i+1 >= len(args) {
				usageError("--dir needs a folder name after it: `sboot start <course> --dir my-game`")
			}
			i++
			opts.dir = args[i]
		case !terminated && (a == "--name" || strings.HasPrefix(a, "--name=")):
			if cmd != "repo" {
				usageError("--name only means something for `sboot repo`")
			}
			if v, found := strings.CutPrefix(a, "--name="); found {
				opts.name = v
				break
			}
			if i+1 >= len(args) {
				usageError("--name needs a repo name after it: `sboot repo --name my-word-game`")
			}
			i++
			opts.name = args[i]
		case !terminated && a == "--no-color":
			noColorFlag = true
		case !terminated && (a == "--help" || a == "-h"):
			printHelp(os.Stdout, false)
			exitWith(0)
		case !terminated && strings.HasPrefix(a, "-") && a != "-":
			usageError("unknown flag %q", a)
		default:
			if len(pos) >= maxPos {
				usageError("unexpected argument %q", a)
			}
			pos = append(pos, a)
		}
	}
	return pos
}

// requireRepo locates the workspace or refuses with the copy every graded verb
// shares (the ux-v2 error tile): what is missing, then the next move.
func requireRepo(doing string) repo {
	r, err := findRepo()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: no course workspace here — nothing to %s.\n", doing)
		fmt.Fprintln(os.Stderr, "sboot: `sboot courses` lists them; `sboot start <id>` begins one.")
		exitWith(2)
	}
	return r
}

// resolveGradedStage settles which stage a graded verb runs against: an explicit
// argument wins (validated, cosmetically resolved to the manifest's id); no
// argument means the CURRENT lab — first live stage the server has not verified,
// server truth online, cache offline (§11.c).
//
// The frontier ("every live lab is verified") is a normal state, not an error:
// `onFrontier` renders it and its return becomes the exit code.
func resolveGradedStage(r repo, ga *gradedArgs, verb string, onFrontier func(*frontierInfo) int) string {
	if ga.stage != "" {
		if stageRe.FindString(ga.stage) == "" {
			fmt.Fprintf(os.Stderr, "sboot: stage %q must start with its lab number (e.g. 01-boot)\n", ga.stage)
			exitWith(2)
		}
		resolved, _ := resolveStageArg(r.course, ga.stage)
		return resolved
	}
	ga.defaulted = true
	st := loadState()
	lab, fr, src, err := currentLab(st, r.course)
	saveQuietly(st)
	if err != nil {
		// A bare hint after a build that died, where the current lab cannot be known
		// (offline with no progress cached, or no lab list): the dead build's lab, as
		// hint answered before it synced first (D-WIN-4, G142; G4638). Nothing synced,
		// so nothing can have dropped the run.
		if verb == "hint" {
			if b := st.blockedStage(r.course); b != "" {
				ga.lastRun = true
				return b
			}
		}
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		// Whatever the reason: a refusal, no network, SBOOT_OFFLINE (G6993).
		fmt.Fprintf(os.Stderr, "sboot: name the lab instead: `sboot %s <stage>`. Or run `sboot whoami`: it shows whether you are signed in and the platform answers.\n", verb)
		exitWith(2)
	}
	// BARE `sboot test` AND `sboot hint` FOLLOW THIS MACHINE'S LAST RUN THAT DID
	// NOT PASS (sprint 11 #157, sboot-v0.24.0; the kir W1 review's D-LINUX-2 and
	// K-8, ledger G2611/G2612). One rule, both verbs, both sides of the frontier:
	//
	//   the lab your last run here did not pass — a build that died (blocked),
	//   else a graded run below full marks (red) — unless your account has
	//   verified that lab since; otherwise the first live lab your account has
	//   not verified.
	//
	// "Since" is mergeSync's (state.go forgetRunsVerifiedSince): a sync that shows
	// the run's lab verified where the cache it replaces did not drops the run, so
	// a red lab whose fix went up from another machine stops answering (the
	// 2026-09-23 skeptic's stale red, G351/G464), while a red RE-TEST of a lab this
	// machine already knew was verified keeps answering — the lap's `sboot test
	// 05-idt-faults` on an account at lab 08, whose bare `sboot hint` said "Run
	// `sboot test 08-own-the-map` first" three times, and whose bare `sboot test`
	// recorded a 0/10 on the wrong lab. A full-marks run on that lab ends it (a
	// local passing submit too: runGraded → setLastRed). Before 0.24.0 the rule
	// held at the frontier only, and below it for `hint` alone, skipping every red
	// run on a verified lab (G464). `submit`, `explain`, `reveal` and `debug` keep
	// the account's current lab: a resubmit is a decision (R1-7).
	if verb == "test" || verb == "hint" {
		if run := st.unfinishedRun(r.course); run != "" && (fr != nil || run != lab.Stage) {
			ga.lastRun = true
			return run
		}
	}
	if fr != nil {
		// Every live lab is verified and nothing on this machine is unfinished:
		// the frontier's own answer (D-MACOS-5 / D-WIN-6 put the red lab above).
		// The list is old when it could not be asked for again, or when her progress was not answered
		// either and this run did not have it from the platform (G6999).
		if _, fetched := fetchedManifest[r.course]; labListOld[r.course] || src != "server" && !fetched {
			fmt.Fprintln(os.Stderr, "sboot: this goes by the lab list as of last sync.")
		}
		exitWith(onFrontier(fr))
	}
	return lab.Stage
}

// hintStage is which lab a `sboot hint` is about — the learner's word if they gave
// one, else the current-lab rule, with ONE exception that comes before it:
//
// THE LAST FAILED RUN OUTRANKS THE FRONTIER (2026-09-02 review round, D-WIN-4).
// Bare `sboot hint` otherwise asks the ACCOUNT which lab is next, and on an account
// with every live lab verified the honest answer is "all live labs are verified —
// nothing to hint. Nice work" — printed, on a Windows machine that had just told
// the learner `stuck? sboot hint`, seconds after a build that could not link. Lab
// 00's own promise ("a new machine, months from now proves itself by running the
// same test") creates exactly that learner. A local run that produced no verdict at
// all is fresher than any server frontier and is cleared the moment anything
// grades, so preferring it cannot strand a working learner on a stale lab.
//
// A function rather than inline in main() so the preference is pinned against the
// frontier it beats (onboarding_test.go, G142): the frontier path exits the
// process, which is exactly what a regression would do inside a test.
//
// The LAST RED RUN is the second exception, and it applies only AT THE FRONTIER
// (2026-09-13 review round, D-MACOS-5 / D-WIN-6; resolveGradedStage): a run that
// graded 8/14 on an already-verified lab — the returning learner re-proving lab 05
// on a new machine, which lab 00 tells them to do — left the frontier to answer,
// and the frontier said "nothing to hint" over a run that had just printed
// `stuck? sboot hint`. Since 2026-10-03 (G464, resolveGradedStage) it answers
// below the frontier too, and since sboot-v0.24.0 (G2611/G2612) for bare `sboot
// test` as well, on a lab the account holds verified included — unless the
// account verified it AFTER the run: a stale red on lab 03, never re-run green
// locally because the fix went up through the web's Complete from elsewhere,
// would otherwise answer every bare hint on lab 04 (skeptic, 2026-09-23 —
// measured), and the sync that first shows 03 verified drops it (state.go
// forgetRunsVerifiedSince). A local passing submit clears the red itself.
//
// THE SAME LAB A BARE `sboot test` TAKES (G4638, sboot-v0.25.0). Until then a blocked run
// was read here, before resolveGradedStage synced, so after a build that died on a lab
// the account then recorded complete elsewhere, bare hint answered the dead build's lab
// while bare test (whose sync drops that run, forgetRunsVerifiedSince) took the current
// one. The blocked run now goes through the same rule as test (state.go unfinishedRun
// reads it first), which still puts it before the frontier; only where the current lab
// cannot be known at all does hint fall back to it unsynced (resolveGradedStage).
func hintStage(r repo, ga *gradedArgs) string {
	return resolveGradedStage(r, ga, "hint", func(fr *frontierInfo) int {
		fmt.Println("all live labs are verified — nothing to hint. Nice work.")
		return 0
	})
}

// frontierMessage is the S5 tile: every live lab verified, said plainly, exit 0.
func frontierMessage(course string, fr *frontierInfo) int {
	fmt.Printf("all live labs in %s are verified — nothing new to grade.\n", course)
	if fr.next != nil {
		fmt.Printf("lab %s (%s) is next and not yet published; labs open in order as they land.\n",
			labNumber(fr.next.Stage), labSlug(fr.next.Stage))
	} else {
		fmt.Println("new labs open in order as they land.")
	}
	fmt.Println("meanwhile: `sboot courses` — the rest of your path.")
	return 0
}

// gradedHeader prints the always-visible stage line — `grading 02-glass-cockpit
// — "The glass cockpit"` — on stderr (messaging; the verdict on stdout must
// survive `2>/dev/null`). When the stage was defaulted, the line says so and
// names the override, which is what makes the default legible (§11.c).
//
// A stage the rule took from this machine's last run that did not pass says so
// (G2612): "your current lab" over lab 05 on an account at lab 08 would read as
// a wrong answer, and naming why is what makes the rule legible.
func gradedHeader(verbing, course, stage, verb string, ga gradedArgs) {
	p := painter(os.Stderr)
	line := verbing + " " + stage
	if t := labTitle(course, stage); t != "" {
		line += fmt.Sprintf(" — %q", t)
	}
	line = p(ansiAmber, line)
	switch {
	case ga.defaulted && ga.lastRun:
		line += p(ansiDim, "   # following your last run here, which did not pass — name a stage to pick another")
	case ga.defaulted:
		line += p(ansiDim, fmt.Sprintf("   # your current lab; sboot %s <stage> overrides", verb))
	}
	fmt.Fprintln(os.Stderr, line)
}

// welcomeAheadLine is the one line under a bare `sboot submit`'s header when the
// lab it grades is lab 00 but the work in the tree is already the next lab's
// (DF-S-7, Puneet's dogfood: a bare submit graded lab 00 while he was writing lab
// 01). The product shape is the PM's and the TL's, 2026-10-16: name it, do not
// ask, do not block — lab 01 is locked behind lab 00 for everyone (G651), so
// lab 00 is the only lab this submit can grade.
//
// Narrow on purpose: only a DEFAULTED stage (an explicit `sboot submit 00-…` is
// the learner's own choice), only a welcome lab (a later lab's own work is the
// work), and only when there is work ahead of it — the tree's tracked source
// differs from the starter commit (lab 00 asks for no edit), or this machine
// has graded, hinted or failed the next live lab. "" otherwise.
func welcomeAheadLine(st *guidanceState, r repo, stage string, defaulted bool) string {
	if !defaulted || !isWelcomeLab(stage) {
		return ""
	}
	labs, _ := cachedLabsInfo(r.course)
	next, seen := "", false
	for _, l := range labs {
		if seen && l.Live {
			next = l.Stage
			break
		}
		seen = seen || l.Stage == stage
	}
	if next == "" {
		return ""
	}
	if !st.hasLocalWork(r.course, next) && !sourceChangedSinceStart(r) {
		return ""
	}
	n, w := labNumber(next), labNumber(stage)
	return fmt.Sprintf("your changes look like lab %s's work; lab %s opens once lab %s is complete, so this grades lab %s (your setup).", n, n, w, w)
}

// starterPublishSubject is how the subject of every commit the public starter
// repos' publish script makes ends: scripts/publish-starter.sh:802 commits
// "${REPO_NAME%-starter} starter — the workspace a learner starts from" (copied
// from there; change both together). A learner who `git clone`s a starter gets
// that repo's whole publish history, whose root is the FIRST publish, not the
// one the clone holds.
const starterPublishSubject = " starter — the workspace a learner starts from"

// sourceChangedSinceStart reports whether the learner's tree, as git tracks it,
// differs from the starter it began as: the newest starter-publish commit when
// the history has one (a `git clone` of a public starter), else the root commit
// (`sboot start`'s "start <course>", or the "Initial commit" of a `gh repo create
// --template` repo — each holds the starter as the learner got it). Every answer
// git cannot give reads as unchanged: no repo, no git, a Mac whose git is the
// Command Line Tools shim (asking it opens Apple's install dialog), or a history
// git cannot walk.
func sourceChangedSinceStart(r repo) bool {
	if !isDir(filepath.Join(r.dir, ".git")) || devToolsAbsent(hostOS) {
		return false
	}
	if _, err := exec.LookPath("git"); err != nil {
		return false
	}
	b, err := gitRun(r.dir, "log", "--format=%H %s", "HEAD")
	if err != nil {
		return false
	}
	base := ""
	for _, line := range strings.Split(string(b), "\n") {
		// git log is newest first, so the first match is the latest publish.
		if h, subject, ok := strings.Cut(line, " "); ok && strings.HasSuffix(subject, starterPublishSubject) {
			base = h
			break
		}
	}
	if base == "" {
		b, err = gitRun(r.dir, "rev-list", "--max-parents=0", "HEAD")
		roots := strings.Fields(string(b))
		if err != nil || len(roots) == 0 {
			return false
		}
		base = roots[len(roots)-1]
	}
	// --quiet exits 1 when there are differences, 0 when none; anything else is
	// git failing, which is not a change. Cargo.lock, at any depth, is not the
	// learner's work: lab 00's own `cargo test` can rewrite the tracked lockfile
	// (a newer cargo re-serialises it), and an untouched lab 00 would then read
	// as changed (G970).
	tree := r.treeName()
	_, err = gitRun(r.dir, "diff", "--quiet", base, "--", tree, ":(exclude,glob)"+tree+"/**/Cargo.lock")
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 1
}

func main() {
	// FIRST, before a single byte is written: on Windows the console renders this
	// binary's UTF-8 as cp437 mojibake unless it is told otherwise, and the runes
	// affected (`·`, `▸`) are on the very first screen (console_windows.go, D-WIN-3).
	// A no-op everywhere else.
	enableUTF8Console()
	// With CDPATH exported from her shell, `cd` in a script may enter another folder of the same
	// name, and it prints the folder it entered: a course's build script that reads what follows a
	// `cd` then stops on right code (G7276). Here and not in buildEnv: the engine is started with no
	// environment of its own (grade.go), so it has ours, and its ordinary [[run]] steps have the engine's.
	os.Unsetenv("CDPATH")
	// A relative TMPDIR is another folder for each program that reads it from its own, so right code did not
	// build, or its run's record went astray (G7309). Without it all of them use the system's own. Not made
	// absolute: that would make a folder in her project, one named `~` for `TMPDIR="~/tmp"`.
	if tmp := os.Getenv("TMPDIR"); hostOS != "windows" && tmp != "" && !filepath.IsAbs(tmp) {
		os.Unsetenv("TMPDIR")
	}
	args := os.Args[1:]
	if next, found := stripFlag(args, "--no-color"); found {
		noColorFlag = true
		args = next
	}
	if hasFlagBefore(args, "--version") {
		fmt.Println("sboot", version)
		exitWith(0)
	}

	// Bare `sboot` is the orientation screen — where am I, what's next, how —
	// exit 0 (§11.b). Usage lives in `sboot help`.
	if len(args) == 0 {
		bringsLab = "status"
		exitWith(runStatus(false))
	}
	if len(args) == 1 && args[0] == "--json" {
		bringsLab = "status"
		exitWith(runStatus(true))
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		printHelp(os.Stdout, hasFlagBefore(args[1:], "--all"))
		exitWith(0)
	}

	cmd, rest := args[0], args[1:]
	var ga gradedArgs

	// Retired in sboot-v0.25.0 (Puneet, 2026-12-22; G5182). It answers, whatever its arguments,
	// because older messages and pages go on naming it. Not in the switch: no list offers it.
	if cmd == "fetch" {
		fmt.Fprintln(os.Stderr, "sboot: `sboot fetch` is gone. `sboot test` downloads a lab's tests by itself: run that instead.")
		exitWith(2)
	}

	if bringing[cmd] {
		bringsLab = cmd
	}

	switch cmd {
	case "version":
		fmt.Println("sboot", version)
		exitWith(0)

	case "courses":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runCourses())

	case "login":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runLogin())

	case "logout":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runLogout())

	case "whoami":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runWhoami())

	case "repo":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runRepo(ga.yes, ga.name))

	case "upgrade", "update": // `update` is the alias; help and the manual name `upgrade`
		parseCommon("upgrade", rest, 0, &ga)
		exitWith(runUpgrade(ga.force))

	case "completion":
		exitWith(runCompletion(rest))

	case "start":
		pos := parseCommon(cmd, rest, 1, &ga)
		course := env("SBOOT_COURSE", "")
		if len(pos) == 1 {
			course = pos[0]
		}
		if course == "" {
			exitWith(startNoArg())
		}
		runStart(course, ga.dir, ga.yes)
		exitWith(0)

	case "resume":
		// One positional, and it is required: resume is about a workspace that
		// already exists somewhere, and guessing which one is exactly the kind of
		// help that picks the wrong repo.
		pos := parseCommon(cmd, rest, 1, &ga)
		if len(pos) != 1 {
			usageError("`sboot resume` needs a folder or a git URL: `sboot resume ~/sourceboot-rust-for-beginners`")
		}
		exitWith(runResume(pos[0]))

	case "where":
		parseCommon(cmd, rest, 0, &ga)
		exitWith(runWhere())

	case "debug":
		// Wraps the course grader's own `debug` (the workspace split moved xtask/
		// out of the learner's repo, so `cargo xtask debug` is inert there).
		pos := parseCommon(cmd, rest, 1, &ga)
		if len(pos) == 1 {
			ga.stage = pos[0]
		}
		r := requireRepo("debug")
		stage := resolveGradedStage(r, &ga, "debug", func(fr *frontierInfo) int {
			fmt.Fprintln(os.Stderr, "sboot: all live labs are verified — name the stage to boot: `sboot debug <stage>`.")
			return 2
		})
		gradedHeader("debugging", r.course, stage, "debug", ga)
		exitWith(runDebug(r, stage))

	case "run":
		// `sboot run [<lab>]` (run.go): no flags of its own — parseCommon refuses
		// --json and --checks for every verb but test/submit — and no header: the
		// course's command prints the run's banner.
		pos := parseCommon(cmd, rest, 1, &ga)
		stage := ""
		if len(pos) == 1 {
			stage = pos[0]
		}
		writesNoState = true
		r := requireRepo("run")
		exitWith(runRun(r, stage))

	case "hint":
		// Two optional positionals: [stage] [check]. A stage always leads with
		// digits and a check id never does, so one argument is unambiguous.
		pos := parseCommon(cmd, rest, 2, &ga)
		switch len(pos) {
		case 1:
			if stageRe.FindString(pos[0]) != "" {
				ga.stage = pos[0]
			} else {
				ga.check = pos[0]
			}
		case 2:
			ga.stage, ga.check = pos[0], pos[1]
		}
		r := requireRepo("hint")
		stage := hintStage(r, &ga)
		exitWith(runHint(r, stage, ga.check, ga.defaulted))

	case "explain":
		// Same [stage] [check] shape as `hint` — the two verbs are rungs of one
		// ladder and a learner should not have to re-learn the arguments to climb.
		pos := parseCommon(cmd, rest, 2, &ga)
		switch len(pos) {
		case 1:
			if stageRe.FindString(pos[0]) != "" {
				ga.stage = pos[0]
			} else {
				ga.check = pos[0]
			}
		case 2:
			ga.stage, ga.check = pos[0], pos[1]
		}
		r := requireRepo("explain")
		stage := resolveGradedStage(r, &ga, "explain", func(fr *frontierInfo) int {
			fmt.Println("all live labs are verified — nothing to explain. Nice work.")
			return 0
		})
		exitWith(runExplain(r, stage, ga))

	case "reveal":
		// One positional only: reveal is per LAB (the server serves that lab's
		// module skeleton, then its reference), not per check.
		pos := parseCommon(cmd, rest, 1, &ga)
		if len(pos) == 1 {
			ga.stage = pos[0]
		}
		r := requireRepo("reveal")
		stage := resolveGradedStage(r, &ga, "reveal", func(fr *frontierInfo) int {
			fmt.Println("all live labs are verified — nothing to reveal. Nice work.")
			return 0
		})
		exitWith(runReveal(r, stage, ga.yes))

	case "test":
		pos := parseCommon(cmd, rest, 1, &ga)
		if len(pos) == 1 {
			ga.stage = pos[0]
		}
		r := requireRepo("grade")
		stage := resolveGradedStage(r, &ga, "test", func(fr *frontierInfo) int {
			return frontierMessage(r.course, fr)
		})
		runTest(r, stage, ga)

	case "submit":
		pos := parseCommon(cmd, rest, 1, &ga)
		if len(pos) == 1 {
			ga.stage = pos[0]
		}
		r := requireRepo("submit")
		stage := resolveGradedStage(r, &ga, "submit", func(fr *frontierInfo) int {
			return frontierMessage(r.course, fr)
		})
		runSubmit(r, stage, ga)

	default:
		usageError("unknown command %q", cmd)
	}
}

// startNoArg answers a bare `sboot start`: the catalog and how to pick — nothing
// is created (the ux-v2 start tile; dogfood P4/C2).
func startNoArg() int {
	st := loadState()
	cat, _ := catalog(st)
	saveQuietly(st)
	p := painter(os.Stdout)
	fmt.Println("which course? the catalog:")
	fmt.Println()
	if len(cat) == 0 {
		fmt.Printf("  (unreachable right now — browse it at %s/courses)\n", siteURL())
	} else {
		var live []catalogCourse
		for _, c := range cat {
			if c.Live > 0 {
				live = append(live, c)
			}
		}
		idW, titleW := courseColumns(live, nil)
		rows := catalogRows(p, live, nil, idW, titleW)
		for _, line := range rows {
			fmt.Println(line)
		}
	}
	fmt.Println()
	fmt.Printf("pick one:  %s\n", p(ansiGreen, "sboot start "+firstLive(cat)))
	fmt.Println(p(ansiDim, "(nothing was created)"))
	return 2
}

// prepare resolves everything a local grading run needs: the lab's tests and the
// grading engine from the cache, staged next to the learner's os/ tree.
//
// This is where the entitlement check happens, on the FETCH and in planStops (cache.go, P174):
// where the platform can be asked, a lab the plan holds shut stops here. `sboot test` needs the cache, and the cache only ever arrives through an
// authenticated, entitlement-checked download, so someone who never signed in has no
// tests and nothing to run. There is deliberately no re-validation that can fail closed: a
// cached lab must keep grading with no network at all (architecture.md), and a
// client-owned re-check would bake a policy decision into a binary we cannot recall
// while catching only honest, well-connected people
// (the workspace-split design "Entitlement: a server-issued grant").
func prepare(r repo, stage, verb string) string {
	s, err := ensureSpec(r.course, stage)
	// A course that runs inside WSL2 stops every command that builds on native
	// Windows — test, submit, hint, debug — HERE, before the build and so in place
	// of the rustup/MSVC advice a native build would earn (D-WINDOWS-2, sprint 8
	// #112; wsl2.go). Asked after ensureSpec, so this run's manifest answers when
	// the platform was reached, and before its error is reported, so a cached
	// answer still stops a run the platform refused or could not be reached for.
	// No request of its own.
	if hostOS == "windows" && wsl2Stops(courseWindowsMode(r.course, loadState())) {
		reportWSL2(os.Stderr, r.course, "nothing was built")
		exitWith(2)
	}
	if planStops(r, stage, verb, err) {
		exitWith(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}
	nameExtras(s, stage)
	run, err := stageRun(s, r)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}
	return run
}

func runTest(r repo, stage string, ga gradedArgs) {
	code := runTestCode(r, stage, ga)
	// The repo nudge (P-21), on the practice loop's own terms: at most once a day,
	// and only when there is a local repo with no remote. `test` runs dozens of
	// times an hour, so anything more often is noise in the one loop that must
	// stay quiet.
	repoNudge(r, stage, true)
	exitWith(code)
}

// runTestCode is `sboot test`, returning its exit code instead of taking it.
// Split out 2026-09-02 so `sboot resume` can end on the first lab's checks — the
// proof that a rebuilt machine really can grade — without a second copy of the
// run, the ladder bookkeeping and the L2a "graded nothing" rule.
func runTestCode(r repo, stage string, ga gradedArgs) int {
	gradedHeader("grading", r.course, stage, "test", ga)
	// Before the state is loaded: a run that waits must read what the one before it wrote.
	run, err := workDir(r.course, r.dir)
	holdProject(run, err, "test")
	defer releaseProject()
	// Where this course's work is, recorded on every test (resume.go): the
	// command a learner runs most is what keeps the record current for a workspace
	// made by an older CLI or moved since. And a starter graded against a later
	// lab is told so BEFORE the verdict (G597), because prepare can end the run.
	//
	// ONE load serves the record, the note and the grade (G603): prepare does not
	// touch state.json. The save before prepare stays, because prepare can exit and
	// the record must outlive that, but it writes only when the record changed.
	st := loadState()
	origin, _ := existingRemote(r.dir)
	st.recordWorkspace(r.course, r.dir, origin)
	freshScaffoldNote(os.Stderr, st, r)
	saveQuietly(st)
	run = prepare(r, stage, "test")
	st = loadState() // again: the answer about the plan is in it (askLocks)
	noteRan(r.course, stage)
	if !toolchainHere(run) {
		return 2
	}

	// Failure guidance: read the per-check consecutive-failure counters BEFORE
	// grading, so we can tell the grader which checks have earned the Layer 2
	// ladder (the failure-guidance spec). The grader itself stays historyless.
	jsonMode = ga.jsonOut
	// The task list is the default on a converted lab (grader/tasks.go); --checks
	// and --json ask for the flat list (the JSON verdict is per check already).
	tasksMode = !ga.checks && !ga.jsonOut
	res := runGrader(run, r.course, stage, st.tierSpec(r.course, stage), "", r.tree)
	tidyAfter = &r
	tasksMode = false
	if projectLost() {
		return 2
	}
	// Recorded BEFORE the launch-failure exit, because a run that never reached a
	// check is exactly the run `sboot hint` had nothing to say about (F00-5).
	st.noteRunError(r.course, stage, res)
	if res.launchFailed {
		saveQuietly(st)
		reportGraderMissing(r, res.launchErr)
		return 2
	}
	st.recordRun(r.course, stage, run, res.checks, res.tasks)
	st.recordScore(r.course, stage, res.score, res.max)
	if err := st.save(); err != nil {
		debugf("could not save guidance state: %v", err)
	}

	// A RUN THAT GRADED NOTHING IS NOT A SCORE OF ZERO (ledger L2a/L2b). The build
	// failed, or the engine refused the lab: either way the learner has just read the
	// real diagnosis — their compiler's own output, streamed live — and the honest
	// record of that is NO record. Reporting 0/0 would tell them their work scored
	// nothing, and would write a stage_completions row a broken toolchain and a hard
	// lab are indistinguishable in.
	//
	// The run is not lost: noteRunError above put the REASON in state.json, which is
	// what `sboot hint` answers with (L28), and the "stuck?" line below still points
	// at it. Under --json nothing lands on stdout either, for the same reason and by
	// the same rule the launch-failure path above already followed: no verdict, no
	// verdict object.
	if res.graded() {
		if ga.jsonOut {
			printVerdictJSON("test", r.course, stage, res)
		}
		if err := reportPractice(r.course, stage, res.score, res.max, res.passed, res.detail, res.checks); err != nil {
			reportPracticeFailure(err)
		}
	}
	if res.downloadFailed {
		// The command to run again, and no "stuck?": there is no error of theirs to
		// be stuck on (sprint 23 #348).
		fmt.Fprintln(os.Stderr, downloadRetryLine("test", stage))
	} else if res.exitCode != 0 {
		if note := leftOutNote(r, run, stage, res.buildFailed); note != "" {
			fmt.Fprintln(os.Stderr, "sboot: note: "+note)
		}
		// The stuck deep link (§11.i): the free ladder in the terminal, the
		// explain chat on the page — never a terminal AI command.
		p := painter(os.Stderr)
		fmt.Fprintf(os.Stderr, "stuck?  %s · %s\n", p(ansiGreen, "sboot hint"),
			stageStuckURL(r.course, stage))
	}
	return res.exitCode
}

// stageStuckURL is the lab page's Stuck? anchor — where the ladder's web mirror
// and the metered explain chat live (§11.i).
func stageStuckURL(course, stage string) string { return labPageURL(course, stage) + "#stuck" }

// labPageURL is the lab page itself, with no part of it named.
func labPageURL(course, stage string) string {
	return fmt.Sprintf("%s/courses/%s/stages/%s", siteURL(), course, stage)
}

// gradeOnLabPage is where a submit that lost its answer sends the learner: the
// lab page's Code Review tab, which holds the grade. Not stageStuckURL — since D5
// `#stuck` opens the Guru chat, which is help, not the grade (G604).
func gradeOnLabPage(course, stage string) string {
	return "your lab page shows the grade: " + labPageURL(course, stage) + "#review"
}

// printVerdictJSON is `--json`'s verdict object (§12.2 rule 6), on stdout.
func printVerdictJSON(command, course, stage string, res graderRun) {
	checks := make([]map[string]any, 0, len(res.checks))
	for _, c := range res.checks {
		row := map[string]any{"id": c.id, "pass": c.pass, "points": c.points, "desc": c.desc}
		if c.absent {
			// Additive (§12.2 rule 6): a row the listing read as not started says
			// so, instead of reading as a plain failure.
			row["state"] = "absent"
		}
		checks = append(checks, row)
	}
	b, _ := json.MarshalIndent(map[string]any{
		"command": command, "course": course, "stage": stage,
		"score": res.score, "max_score": res.max, "passed": res.passed,
		"exit": res.exitCode, "checks": checks,
	}, "", "  ")
	fmt.Println(string(b))
}

// runDebug boots the stage under QEMU frozen for a debugger, by handing off to the
// course grader's own `debug` subcommand.
//
// It exists because of the workspace split: `xtask/` is no longer in the learner's
// repo, so the `cargo xtask` alias in their root `.cargo/config.toml` is inert there
// and `cargo xtask debug` — which 04-debugging tells them to run — cannot work. The
// grader is in the cache, so this stages the run exactly as `sboot test` does and
// invokes it there.
//
// stdio is INHERITED rather than captured: QEMU freezes waiting for gdb on :1234, so
// this is an interactive, long-running foreground process, not something to buffer and
// report on. There is no verdict here and nothing is recorded.
func runDebug(r repo, stage string) int {
	run, err := workDir(r.course, r.dir)
	holdProject(run, err, "debug")
	run = prepare(r, stage, "debug")
	noteRan(r.course, stage)
	if !toolchainHere(run) {
		return 2
	}
	// A course whose manifest names the engine for `debug` (kernel-in-c, which has
	// no xtask; sprint 19 #293) boots through it, on the engine's own QEMU line plus
	// `-gdb tcp:127.0.0.1:1234 -S` (grader/personrun.go Debug; run.go bootThroughEngine;
	// the loopback bind is sprint 19 Decision B23). Every other
	// course runs its xtask's `debug` as before (kernel-in-rust, G2645).
	if m, ok := cachedManifest(r.course); ok && namesEngine(m.Debug) {
		engine, err := judgeBinary(r.course)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
			return 2
		}
		lg, code := resolveForBoot(r, run, engine, stage)
		if code != 0 {
			return code
		}
		return bootThroughEngine(r, run, engine, stage, lg, m.Debug, "debug")
	}
	cmd := exec.Command("cargo", "xtask", "debug", stage)
	cmd.Dir, cmd.Env = run, buildEnv()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "sboot: could not start the debugger: %v\n", err)
		return 2
	}
	return 0
}

// reportPracticeFailure explains why the practice run was not recorded.
//
// WHY THIS IS NOT ONE MESSAGE: two very different failures arrive here. If the
// platform never answered (offline, wrong SBOOT_API_URL, platform down) then the
// reassurance is true — practice is local, losing the telemetry costs the learner
// nothing. If the platform answered 401/403 it is false and actively misleading:
// the run was refused, not lost, and no amount of retrying will change it. Until
// 2026-07-25 both printed "could not reach the platform … that's fine, it's
// practice", which sent a learner who had hit an access lock off to debug their
// network. `sboot submit` always got this right ("submission rejected: …").
func reportPracticeFailure(err error) {
	// Asked for, not a failure: one line, no "could not reach" — the network was
	// never tried, and nothing about the learner's connection is in question.
	if errors.Is(err, errPracticeOffline) {
		fmt.Fprintln(os.Stderr, "\nsboot: SBOOT_OFFLINE is set, so this practice run was NOT recorded — that's fine, it's practice.")
		return
	}
	if errors.Is(err, errPracticeSignedOut) {
		sayNotSignedIn("stayed on your machine")
		return
	}
	var ae *apiError
	if errors.As(err, &ae) {
		switch ae.status {
		case http.StatusForbidden:
			if planWord(ae.lock) { // she may have completed it: "not open yet" is false then
				fmt.Fprintf(os.Stderr, "\nsboot: this practice run was not recorded: %s\n", serverMessage(ae.msg))
				return
			}
			fmt.Fprintf(os.Stderr, "\nsboot: this lab is not open to you yet: %s\n", serverMessage(ae.msg))
			fmt.Fprintf(os.Stderr, "sboot: nothing is wrong with your setup — open %s to unlock it.\n", apiURL())
			return
		case http.StatusUnauthorized:
			// NOT SIGNED IN is not the same event as a token that stopped working,
			// and `sboot test` is promised as "free, offline, unlimited" — so a
			// learner who never logged in must not have a green run closed by a
			// three-line credentials error that reads as "your run did not count"
			// (dogfood F00-8). resolveToken's "dev" source is exactly "nothing is
			// configured here": one dim line, and what it would buy them. The run WAS
			// sent (to a platform she named), so the line may not say it stayed (G6920).
			if _, source := resolveToken(); source == "dev" {
				sayNotSignedIn("was not recorded")
				return
			}
			fmt.Fprintf(os.Stderr, "\nsboot: the platform did not accept your token: %s\n", serverMessage(ae.msg))
			sayTokenWay("reconnect")
			return
		case http.StatusTooManyRequests:
			// Ledger C8b: the platform answered, so "could not reach" sent a learner
			// to debug a network that was fine. The run itself is unaffected either way.
			fmt.Fprintf(os.Stderr, "\nsboot: the platform is limiting requests right now and did not record this run: %s\n", serverMessage(ae.msg))
			fmt.Fprintln(os.Stderr, "sboot: wait a few minutes before the next one. Your result above stands, and nothing on your machine needs fixing.")
			return
		case http.StatusUpgradeRequired:
			fmt.Fprintf(os.Stderr, "\nsboot: this sboot is too old for the platform to record the run: %s\n", serverMessage(ae.msg))
			fmt.Fprintln(os.Stderr, "sboot: run `sboot upgrade` — your result above stands.")
			return
		}
		// Any other answer is still an answer: say so, and quote it.
		fmt.Fprintf(os.Stderr, "\nsboot: the platform answered but did not record this practice run: %s\n", serverMessage(ae.Error()))
		fmt.Fprintln(os.Stderr, "sboot: that's fine, it's practice — your result above stands.")
		return
	}
	fmt.Fprintf(os.Stderr, "\nsboot: could not reach the platform (%v)\n", err)
	fmt.Fprintln(os.Stderr, "sboot: your practice run was NOT recorded — that's fine, it's practice.")
}

// sayNotSignedIn is the one line under a run nobody is signed in for. What became of the run is the
// caller's to say: "stayed on your machine" only when it was not sent.
func sayNotSignedIn(run string) {
	fmt.Fprintf(os.Stderr, "%s\n", painter(os.Stderr)(ansiDim,
		"not signed in, so this run "+run+" — `sboot login` and your next runs are saved to your account."))
}

// reportGraderMissing explains a grader that never started, as opposed to one that
// ran and failed the code. Shared by `sboot test` and `sboot submit` — the missing
// piece is the same one either way, and submit adds the sentence that explains why
// it needs the same tools practice does.
func reportGraderMissing(r repo, err error) {
	var tmp *tempFolderError
	if errors.As(err, &tmp) {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", tmp)
		return
	}
	tool := missingTool(err)
	switch {
	case tool == "":
		fmt.Fprintf(os.Stderr, "sboot: could not run the grader: %v\n", err)
	case tool == emulatorBinary:
		// The run stops before the boot (G1451): say that nothing was scored, since
		// the course's first lab is about exactly this tool and a score would read
		// as a verdict on the learner's kernel.
		fmt.Fprintf(os.Stderr, "sboot: %s is not installed (or is not on your PATH), and this lab boots your kernel in it — nothing ran, nothing was scored.\n", tool)
	default:
		fmt.Fprintf(os.Stderr, "sboot: %s is not installed (or is not on your PATH).\n", tool)
	}
	for _, line := range installHint(tool, rustChannel(r.dir)) {
		fmt.Fprintf(os.Stderr, "sboot:   %s\n", line)
	}
	if tool != "" && !sentToWSL2(tool) && !isCTool(tool) {
		// The diagnosis this message does NOT make, and it is the common one on
		// Windows: the tool IS installed and this shell's PATH predates it
		// (D-WIN-2 — the lab page says "open a new terminal"; the tool never did).
		fmt.Fprintf(os.Stderr, "sboot:   %s\n", newTerminalNote())
	}
	if tool == emulatorBinary && r.course != "" {
		// What the whole course needs, on the course page that renders it (the
		// manifest's `requirements`, its "What do I need on my machine?" answer).
		fmt.Fprintf(os.Stderr, "sboot:   what this course needs on your machine: %s/courses/%s#faq\n", siteURL(), r.course)
	}
}

// reportSubmitGraderMissing is the submit half, and it teaches the relationship
// rather than reporting a failure.
//
// The learner's likely model is "test runs here, submit runs there", so "missing
// binary" reads as our problem to fix. It is not: since D8 the official grade is
// computed from the run THEIR machine makes (the grading design),
// so a machine that cannot run `sboot test` cannot submit either, and no flag
// changes that. Say what submit actually does, then name the tool and how to get it.
func reportSubmitGraderMissing(r repo, stage string, err error) {
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "sboot: nothing was submitted.")
	if errors.As(err, new(*tempFolderError)) {
		reportGraderMissing(r, err) // no tool is missing: its own line has the whole way out
		return
	}
	fmt.Fprintln(os.Stderr, "sboot: `sboot submit` runs `sboot test` on your machine and sends the captured")
	fmt.Fprintln(os.Stderr, "sboot: result to us for the official grade, so it needs the same tools")
	fmt.Fprintln(os.Stderr, "sboot: `sboot test` does — and they are not there yet:")
	fmt.Fprintln(os.Stderr)
	reportGraderMissing(r, err)
	fmt.Fprintln(os.Stderr)
	fmt.Fprintf(os.Stderr, "sboot: then get `sboot test %s` passing — that is the run submit sends.\n", stage)
	// Deliberately does NOT offer --force. It used to work here, because the server
	// would build and boot for a learner whose machine could not; that is exactly the
	// capability D8 costs, and pointing at a flag that now fails on the server is
	// worse than not mentioning it.
}

// missingTool names the executable that could not be started, from the error
// os/exec returns for it. Empty when the error is not that shape.
func missingTool(err error) string {
	var ee *exec.Error
	if errors.As(err, &ee) {
		return ee.Name
	}
	return ""
}

// installHint returns how to get `tool` on this platform.
//
// Keyed on the tool rather than on the course, because the CLI learns the build
// command from the course's own manifest (`grader.build`) and a C course's missing
// piece is `make`, not rustup. An unknown tool still gets the honest generic answer
// instead of advice about the wrong language.
//
// `channel` is what the workspace's own rust-toolchain.toml pins, or "". It used to
// be the word "nightly", hardcoded — true of the OS courses and false of a course
// that pins stable, whose learners were told the opposite of what their own course
// says (dogfood F00-6). The pin is a property of the repo the learner is standing
// in, so it is read from there; unreadable or absent, the line says only that the
// file decides.
func installHint(tool, channel string) []string {
	switch tool {
	case "cargo", "rustc", "rustup":
		pin := "the course's rust-toolchain.toml pins the exact toolchain"
		if channel != "" {
			pin = "this course pins " + channel + " in rust-toolchain.toml"
		}
		if hostOS == "windows" {
			// The Unix one-liner is not merely the wrong spelling here: typed into
			// PowerShell it produces a red error block about `sh` not being a cmdlet
			// (D-WIN-2). rustup's Windows route is a downloaded .exe, and the
			// prerequisites question it asks is the SAME missing linker toolchain.go
			// answers — so it is named here, before the learner picks blind.
			return []string{
				"install Rust (rustup; " + pin + "):",
				"download and run https://win.rustup.rs/x86_64  (rustup-init.exe, from rustup.rs)",
				"it will ask about Visual C++ prerequisites — take option 1 unless you have them",
			}
		}
		return []string{
			"install Rust (rustup; " + pin + "):",
			"curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh",
		}
	case "nasm":
		return []string{pkgInstall("nasm")}
	case "qemu-system-x86_64", "qemu":
		if sentToWSL2(tool) {
			return qemuOnWSL2()
		}
		return []string{pkgInstall("qemu-system-x86")}
	case "clang", "ld.lld":
		return cInstallHint([]string{tool})
	case "make", "gcc", "cc", "ld":
		if tool == "make" && hostOS != "windows" { // only a C course's build starts it
			return cInstallHint([]string{tool})
		}
		// The C toolchain has a per-OS explanation, not just a per-OS package name
		// (a Mac's is Apple's installer, a Windows box's is Microsoft's), so this
		// case hands over to the file that owns that copy.
		return linkerHint(hostOS)
	case "":
		return []string{"the course's build needs a working toolchain — check `sboot where`."}
	default:
		if line := pkgInstall(tool); line != "" {
			return []string{line}
		}
		return nil
	}
}

// pkgInstall renders the package-manager line for this OS.
//
// macOS gets Homebrew; Linux asks which package manager is actually on the PATH
// (toolchain.go) rather than assuming apt, because the PACKAGE NAME differs and
// not only the command; Windows gets winget, or a sentence for a package with no known id.
//
// The `default` branch used to serve every non-macOS machine on the reasoning that
// a Fedora learner still reads the package's name. On Windows that produced
// `sudo apt install git` — a package manager, a privilege command and an install
// path that none of them exist (D-WIN-2, measured on Windows 11).
func pkgInstall(pkg string) string {
	switch hostOS {
	case "darwin":
		if pkg == "build-essential" {
			return cltInstallLine // the ONE Command Line Tools line
		}
		return "brew install " + strings.TrimSuffix(pkg, "-system-x86")
	case "windows":
		return windowsInstallLine(pkg)
	default:
		return linuxInstallLine(pkg)
	}
}

// apiError is a reply we DID get: the platform answered, and the answer was no.
// It carries the status so callers can separate "refused" from "unreachable".
type apiError struct {
	status int
	msg    string
	// The course id this one was RENAMED to, from the platform's `renamed_to`
	// field (410 Gone; lib/api-gate.ts renamedResponse, 2026-09-01). Empty on
	// every other refusal, and empty against any platform that predates the
	// field — which is what makes it safe to branch on: an absent value reads as
	// "not a rename", the behaviour this binary had before.
	renamedTo string
	// Which plan lock a 403 is ("plan", "lapsed"), from the platform's `lock` field; ""
	// on every other refusal (heardRefusal).
	lock string
	// The refusal came with no sentence of the platform's (a proxy's page, `{}`): msg is
	// fetchManifest's own.
	noSentence bool
}

func (e *apiError) Error() string {
	status := fmt.Sprintf("HTTP %d", e.status)
	if strings.HasPrefix(e.msg, status) { // no sentence came: the message is the status already
		return e.msg
	}
	return e.msg + " (" + status + ")"
}

// serverMessageMax bounds a platform sentence we re-print. The body fetchManifest
// reads is capped at 1 MB, and a `msg` anywhere near that is not a sentence.
const serverMessageMax = 300

// serverMessage is the CLI-side mirror of the platform's safeHeaderValue
// (platform/lib/cli-version.ts): NEVER PRINT A REMOTE STRING AS IF IT WERE OURS
// (2026-09-04, wave-B finding #11 over review finding R-161).
//
// The refusal branches below quote the platform's own sentence, because it is the
// only side that knows which refusal this is. Quoted verbatim, that sentence owns
// our stderr: a `msg` carrying newlines re-printed
//
//	If it keeps failing, delete this course's cache and fetch again:
//	  rm -rf ~/Library/Caches/sboot/courses/os-rust
//
// as its own indented lines, above our own output — putting back, in our voice,
// the exact destructive instruction the classification above exists to withhold.
// Measured against a real httptest server; a 10,000-character message produced
// 10,311 bytes of stderr.
//
// So every branch that echoes a server message folds it to ONE line and clamps it.
// It is the same rule the platform applies to cli.yaml on its way out as a header,
// and it holds for the same reason: SBOOT_API_URL is env-settable, so "the
// platform" is not always ours.
func serverMessage(s string) string { return oneLine(s, serverMessageMax) }

// oneLine is s as one line of at most limit characters, without what a terminal obeys.
func oneLine(s string, limit int) string {
	// Runes, not bytes: the clamp must not be able to cut a multi-byte character in
	// half and print a replacement glyph in the middle of the platform's sentence.
	out := make([]rune, 0, min(len(s), limit)+1)
	space := false
	truncated := false
	for _, r := range s {
		// Every whitespace run — newlines included — becomes one space, so the
		// message can occupy exactly the line we gave it and no other.
		if r == '\r' || r == '\n' || r == '\t' || r == '\v' || r == '\f' || r == ' ' {
			space = true
			continue
		}
		// Left out: what a terminal obeys and does not show. An ESC may clear the screen or colour a
		// line, and a bidi character turns the text after it round. File names come here too.
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if space && len(out) > 0 {
			out = append(out, ' ')
		}
		space = false
		if len(out) >= limit {
			truncated = true
			break
		}
		out = append(out, r)
	}
	if truncated {
		return string(out) + "…"
	}
	return string(out)
}

// ── where: the answer to "so where IS my grader?" ────────────────────────────────
//
// This command exists because two directories is more to explain than one, and if
// that explanation is sloppy the split becomes a support burden. A learner should
// never have to know what XDG means, or go looking under ~/Library on a Mac and
// ~/.local/share on Linux, to answer a question the tool can just answer.
//
// It reads only local state — no network — so it works on a plane and it works when
// the platform is down, which is when someone is most likely to be asking.
func runWhere() int {
	r, err := findRepo()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		return 2
	}
	fmt.Printf("course   %s\n", r.course)
	fmt.Printf("repo     %s\n", r.dir)
	state := repoStateLines(r.dir)
	fmt.Printf("         └─ %s\n", state[0])
	for _, line := range state[1:] {
		fmt.Printf("            %s\n", line)
	}

	s, ok := cachedSpec(r.course)
	if !ok {
		fmt.Printf("tests    (none here yet: `sboot test` downloads them)\n")
	} else {
		labs := s.cachedLabs()
		fmt.Printf("tests    %s\n", s.labsDir())
		fmt.Printf("         └─ spec %s, %d lab(s) cached", s.version, len(labs))
		if len(labs) > 0 {
			fmt.Printf(": %s", strings.Join(labs, " "))
		}
		fmt.Println()
		// The grader is a SEPARATE PROGRAM again, and this command's whole job is to
		// answer "where?" honestly — so it names the file, not the fact.
		//
		// It has been three things in a month: a Rust crate in the learner's repo, then
		// compiled into this binary (which is what "grader <path to xtask>" would have
		// been quietly lying about), and since the distribution split a per-platform
		// binary fetched with the tests and exec'd. The last shape is the one a learner
		// can act on: it is a file they can see, delete, and re-fetch, and it is the
		// thing a support question about "which grader am I running" is really about.
		fmt.Printf("grader   %s\n", s.judgePath())
		fmt.Printf("         └─ fetched for %s with the tests, and checked against a published\n", platformKey())
		fmt.Printf("            SHA-256 before it runs. Not part of `sboot` and separately licensed.\n")
		if st, err := os.Stat(s.buildToolDir()); err == nil && st.IsDir() {
			fmt.Printf("build    %s\n", s.buildToolDir())
			fmt.Printf("         └─ this course's build tooling, cached with its tests.\n")
		}
		if run, err := workDir(r.course, r.dir); err == nil {
			fmt.Printf("scratch  %s\n", run)
			// "+ engine" was true only while the engine was a directory staged in here.
			// It is exec'd from the cache now, so naming it would send anyone who went
			// looking to an empty spot.
			fmt.Printf("         └─ where the grader runs: our tests + this course's build\n")
			fmt.Printf("            tooling, staged beside your %s/.\n", r.treeName())
			// Say which way os/ got there, because the answer decides where a build
			// writes and this command's whole job is to answer "where?" honestly.
			// The symlink is the fast path (edits are picked up with no copy step),
			// and its cost is that what a build writes there (target/, or a C course's
			// metal/out/) lands in the repo rather than here; `sboot start`'s .gitignore
			// covers target/ and build/. Claiming "so your repo stays clean" was the
			// opposite of what the symlink does.
			// `os` is the STAGED name for every course (cache.go linkOSTree), so it
			// is named literally here and the learner's own tree is named beside it —
			// and SAID to be the grader's fixed name (D-LINUX-11 / D-MACOS-9 / D-WIN-10,
			// 2026-09-13), because this is the one screen where a `db/` course's
			// learner meets the word `os/` at all, and unexplained it reads as a leak.
			if linked, err := os.Readlink(filepath.Join(run, "os")); err == nil && (linked == r.osDir() || linked == linkTarget(r)) {
				if r.treeName() == defaultTree {
					// An os-tree course: the names coincide, so there is no leak to
					// explain — "a link named os/ points to your os/" would be a
					// tautology (skeptic, 2026-09-23).
					fmt.Printf("            os/ there is a link to your repo's own os/,\n")
				} else {
					fmt.Printf("            a link named os/ (the grader's fixed staging name) points to your %s/,\n", r.treeName())
				}
				// True in every course, a C one's metal/out/ too, which that .gitignore does not cover (G7273).
				fmt.Printf("            so anything a build writes in it lands in your repo. The .gitignore from\n")
				fmt.Printf("            `sboot start` already covers target/ and build/.\n")
			}
		}
	}
	if dir, err := stateDir(); err == nil {
		fmt.Printf("state    %s\n", filepath.Join(dir, "state.json"))
	}
	return 0
}

// repoStateLines describes what the directory above actually IS, in the three
// states it can be in — a second line only where one earns its place.
//
// It said "This is the git repo" unconditionally until 2026-09-03, including on
// the macOS lap's workspace where `git init` had failed and there was no repo at
// all (G163). `where` exists to answer honestly — it is the command someone runs
// when they are already confused about which directory holds what — so a line
// that asserts a repo it never checked for is the one thing it cannot afford.
//
// The half that never changes is the half the split is about: nothing of ours is
// in this directory, repo or not.
func repoStateLines(dir string) []string {
	const ours = "nothing of ours is in it"
	if !isDir(filepath.Join(dir, ".git")) {
		return []string{
			"your code — no git repo here yet, and " + ours + " either way.",
			"`sboot repo` makes one when you want it.",
		}
	}
	if !gitHasHead(dir) {
		return []string{"your code, in a git repo with no commit yet — " + ours + "."}
	}
	return []string{"your code. This is the git repo — " + ours + "."}
}

// One check's verdict, as reported by the local grader's protocol output. `id` is
// what makes per-check attempt counting possible — and why the counter is keyed on
// it rather than on `desc`, which is prose and would reset every learner's ladder
// the first time a description got reworded.
type localCheck struct {
	id     string
	pass   bool
	points int
	desc   string
	// absent: the engine's listing read this row as not started (its test does
	// not exist yet — grade.go). Left out of the practice report, left alone by
	// the ladder; a flat verdict never sets it.
	absent bool
	// LAYER 0 for this check, verbatim as the engine generated it: what the
	// learner's own run did, never a criterion of ours (grader/guidance.go
	// Observe). Empty for a check that passed, and for a verdict from an engine
	// older than the sixth protocol field.
	//
	// It is carried here for ONE consumer — `sboot hint`'s evidence-selected rung
	// (the failure-guidance spec "EVIDENCE-SELECTED"). state.go stores it per
	// failing check and hint.go matches an authored rung's selectors against it,
	// which is how the ladder's last line can name the cause this learner's run
	// points at rather than listing all four. It is NEVER re-rendered: the engine
	// already printed it, and printing it twice would be a second place for the
	// never-echo-the-rubric rule to be got wrong. ONE EXCEPTION (B115, G4313): a
	// run-gate sentence on a run that counted nothing (hint.go countedNothing), which
	// a bare `sboot hint` repeats whole — the gated rows' Layer 0 on a run whose
	// LBX_GATE record says so (B160), else matched against the old engines' literals.
	// Layer 0 is always the engine's, never the rubric's: no run-gate sentence carries
	// rubric text, the learner's own session line the only thing quoted in one.
	evidence string
	// gated and gate: the run's LBX_GATE record (grader/protocol.go, B160), copied onto
	// every check of the run by parseVerdict — gated is whether the engine wrote one,
	// gate its value ("counted-nothing", "nothing-arrived", or a word a later engine
	// added). One fact about the run, kept per check so every reader of a run's checks
	// (state.go recordListed → hint.go countedNothing) has it. An engine from before the
	// record writes none: gated false, and countedNothing reads the sentences instead.
	gated bool
	gate  string
}

type graderRun struct {
	checks     []localCheck
	score, max int
	passed     bool
	detail     string
	exitCode   int
	// The build command RAN and exited non-zero: the learner's own compile error, or
	// a tool their build needed and could not launch. runGrader returns before a
	// single check is scored, so this run has NO VERDICT — it is not a score of zero
	// (ledger L2a/L2b), and it is what `sboot hint` needs to tell apart from "you
	// have not run the test yet" (dogfood F00-4/5 — lab 00's whole "Stuck?" section
	// is written around reading a red check, and a failed build reaches none).
	//
	// It was a METHOD sniffing the struct's shape (exit 1, nothing scored) until
	// 2026-08-23, deliberately, so that L2a's reflective pin would keep failing while
	// the practice record was still written as 0/0. That defect is now fixed, so the
	// fact is recorded honestly, at the one place that knows it.
	buildFailed bool
	// Of those builds, one whose tool said on stderr that a DOWNLOAD failed
	// (buildlog.go downloadFailedMarker): not the learner's errors to fix.
	downloadFailed bool
	// The task listing the engine wrote beside its verdict (`--tasks-out`, whenever
	// the lab's bundle has a task list, on `sboot test` and `sboot submit` alike):
	// per-check pass/fail/absent and the current task. Nil when the bundle has none;
	// set with `flat` when the terminal printed the flat list (`--checks`, submit).
	// Read by the ladder counter (a check that has not been tried has not failed) and
	// by the bare `sboot hint` target.
	tasks *taskListing
	// The engine ran to a VERDICT and this run carries it: a protocol file was read
	// back and it contained an LBX_SCORE record. False is every other outcome —
	// the build failed, the engine refused the lab, it wrote nothing, it wrote half
	// a file — and false is the DEFAULT, so a path added later that returns early
	// records nothing rather than recording a zero (ledger L2a/L2b).
	//
	// It is a fact set where it is known, not a shape inferred afterwards: 0/0 with
	// no checks is a real verdict for a rubric that has none, and only the code that
	// read the protocol can tell that from a run that never reached one.
	verdict bool
	// The grader could not be STARTED (no cargo on PATH, not a staging root) — which
	// is a different thing from a grader that ran and failed the code, and the two
	// have different consequences on the submit path: `--force` may send a run whose
	// checks failed, and never one that did not start or did not build.
	launchFailed bool
	launchErr    error
	// What the build itself PRINTED, bounded to its head and tail and stripped of
	// colour (buildlog.go). Not a verdict and never rendered back verbatim: it is
	// the text `sboot hint` classifies, which is how a build that died on a missing
	// LINKER gets an answer instead of "the compiler's own output is the hint"
	// (2026-09-02 review round; ledger G140/G141). Empty when the build never
	// started, because there was nothing to print.
	buildOut string
	// What a C course's build did not find on this machine (cbuild.go missingCTools).
	missingTools []string
	// The clang on this machine failed the course's check of it (cbuild.go failedClang).
	clangFailed bool
	// The ENGINE refused this lab and exited >= 2 — it printed a learner-facing
	// reason on stderr and produced no verdict. The third shape of "nothing was
	// graded", beside launchFailed and buildFailed, and it became a shape a
	// learner meets on 2026-09-06 (wave 2): a `course_owned` run refuses a tree
	// that runs code while it compiles, and a cargo config the course did not
	// ship. Recorded where it is known rather than inferred later from
	// `exitCode >= 2`, which is also what a plain grade-below-full-marks is not.
	engineRefused bool
	// Of those refusals, the one at resolve where cargo itself rejected the
	// learner's Cargo.toml, as the engine's record says (`refused=cargo-manifest`
	// on resolve's stdout; grade.go resolveRefusal.refused; G4098): recorded as a
	// build failure (state.go noteRunError), with the lines the refusal quotes as
	// buildOut. The run is still a refusal (exit 2, no verdict) everywhere else.
	cargoRejected bool
	// The lines of a refusal at resolve that name a Cargo.toml in a folder of hers
	// (grade.go manifestLines), "" for any other refusal. Kept for `sboot hint` (B330).
	refusedManifests string
	// Her source files as they stood when the build began, for a run whose evidence is kept
	// (`sboot submit`): what goes up must be what ran (G7210).
	sources map[string][sha256.Size]byte
}

// graded reports whether the ENGINE PRODUCED A VERDICT for this run — the `verdict`
// field above, read through a name that says what the caller is asking.
//
// Everything that records or reports a practice result asks this first, because a
// run that never got a verdict is a failure to grade and not a score of zero.
// "practice run recorded (0/0)" tells a learner whose build just died that their
// work scored nothing, and the row behind it is indistinguishable from "tried the
// lab and failed every check" — a broken install reading as a hard lab in the one
// dataset the dropout curve is built from (ledger L2a/L2b, the testing strategy §1.5).
func (r graderRun) graded() bool { return r.verdict }

// parseVerdict reads the grader's protocol output (grader.EmitProtocol):
//
//	LBX_CHECK\t{PASS|FAIL}\t{points}\t{desc}\t{guidance}\t{id}
//	LBX_GATE\t{counted-nothing|nothing-arrived|…}   (a run the run gate refused; B160)
//	LBX_SCORE\t{got}\t{total}
//
// LBX_GATE is read since 0.25.0: the first one, its value whatever word it is (field
// 2, "" when absent; fields after it are a later engine's and ignored), copied onto
// every check (localCheck.gated, .gate). Every other record this binary does not know
// is skipped, as before — the rule that let 0.24.0 and older read a protocol that
// carries LBX_GATE.
//
// Fields are append-only, so accept >= 4 and treat 5 and 6 as optional — the same
// rule (and the same reason) as the server-side parser: a record from a grader
// newer than this binary must still parse, or every check silently vanishes.
//
// The guidance field is not RENDERED here. The grader has already rendered it,
// capped at the tier we asked for; re-rendering it in the CLI would be a second
// place for the "never echo the rubric" rule to be got wrong. Since 2026-08-23 its
// LAYER 0 tier is nonetheless read out of it and kept on the check — not to print,
// but so `sboot hint` can match an authored rung's evidence selectors against what
// this learner's run actually did (the evidence bridge; see localCheck.evidence).
//
// `ok` is whether an LBX_SCORE record was there at all, and it is what `verdict` is
// set from: a protocol the engine only half wrote (killed mid-write, out of disk)
// parses to 0/0 and must not be recorded as a score of zero (ledger L2a). The score
// line is the right anchor because the engine emits exactly one, always, last.
func parseVerdict(out string) (checks []localCheck, score, max int, ok bool) {
	gated, gate := false, ""
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(l, "\r"), "\t")
		switch {
		case len(f) >= 4 && f[0] == "LBX_CHECK":
			c := localCheck{pass: f[1] == "PASS", desc: f[3]}
			c.points, _ = strconv.Atoi(f[2])
			if len(f) >= 5 {
				c.evidence = layer0(f[4])
			}
			if len(f) >= 6 {
				c.id = f[5]
			}
			checks = append(checks, c)
		case f[0] == "LBX_GATE":
			if !gated {
				gated = true
				if len(f) >= 2 {
					gate = f[1]
				}
			}
		// >= 3, not == 3: LBX_SCORE is append-only too, and this binary lives on
		// a machine we cannot patch. A grader that ever appends a fourth field
		// would make an == 3 parser skip the line entirely and report 0/0 — a
		// plausible-looking wrong verdict, not an error, permanent on that laptop.
		case len(f) >= 3 && f[0] == "LBX_SCORE":
			score, _ = strconv.Atoi(f[1])
			max, _ = strconv.Atoi(f[2])
			ok = true
		}
	}
	// After the loop: the engine writes the record after the last LBX_CHECK.
	for i := range checks {
		checks[i].gated, checks[i].gate = gated, gate
	}
	return
}

// The three control bytes grader/protocol.go packs a check's guidance ladder
// with: US after the `L<n>` tag, RS between tiers, VT standing in for a newline
// inside one tier's text. Spelled out here rather than imported because the CLI
// links NOTHING of the engine — harness/go.mod has no requires at all, and that
// emptiness is what keeps the grading engine out of the public MIT repo
// (the grading-engine distribution decision). Three bytes copied is the price; they are part
// of an append-only wire format, so they do not move.
const (
	guidanceUS = "\x1f"
	guidanceRS = "\x1e"
	guidanceVT = "\x0b"
)

// layer0 unpacks the LAYER 0 tier — the learner's own observation — out of a
// packed guidance field, or "" when the record carries none (a check that
// passed, or an engine that predates the field).
//
// Deliberately tolerant of everything else in there: tiers are append-only and a
// newer engine may pack tags this binary has never heard of, so anything that is
// not `L0` is skipped rather than mis-read. Nothing here is printed but a run-gate
// sentence (B115) — see localCheck.evidence for the consumers.
func layer0(guidance string) string {
	for _, part := range strings.Split(guidance, guidanceRS) {
		tag, text, ok := strings.Cut(part, guidanceUS)
		if !ok || tag != "L0" {
			continue
		}
		return strings.ReplaceAll(text, guidanceVT, "\n")
	}
	return ""
}

func apiURL() string {
	return strings.TrimRight(env("SBOOT_API_URL", defaultAPI), "/")
}

// siteURL is the URL a HUMAN should be sent to, which is not always the one this
// binary talks to. A learner running against a local platform still wants their
// repo's README to link somewhere a reader can actually go, so a loopback API URL
// falls back to the public site.
func siteURL() string {
	if s := os.Getenv("SBOOT_SITE_URL"); s != "" {
		return strings.TrimRight(s, "/")
	}
	u := apiURL()
	if strings.Contains(u, "localhost") || strings.Contains(u, "127.0.0.1") {
		return defaultSite
	}
	return u
}

// siteHost is siteURL as a sentence names it: "sourceboot.com".
func siteHost() string {
	_, host, _ := strings.Cut(siteURL(), "://")
	return host
}

// submissionLink is the ONE way a submit verdict points at its own row's page:
// the server's review_url when it sent one, else the stage page's ?submission=
// deep link built on the API origin. R2R-7 (round-2 dogfood 2026-08-25) — the
// pass and fail paths built this two different ways, and the fail path used
// siteURL(), whose loopback→public-site fallback is right for a README a
// stranger reads and exactly wrong here: against a local platform it printed a
// production URL for a submission that exists only in the local DB. The row
// lives on the deployment this binary just talked to, so the fallback derives
// from apiURL(), the same origin the row was created on.
func submissionLink(reviewURL, course, stage, id string) string {
	if reviewURL != "" {
		return reviewURL
	}
	if id == "" {
		return ""
	}
	return fmt.Sprintf("%s/courses/%s/stages/%s?submission=%s#review", apiURL(), course, stage, id)
}

func authedRequest(method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, err
	}
	// The token order is auth.go's resolveToken: SBOOT_TOKEN env → the stored
	// login (site-matched) → the dev default. Until `sboot login` existed this
	// line read the env var directly with the same default, so a machine with
	// no credentials file behaves byte-identically to every earlier release.
	token, _ := resolveToken()
	req.Header.Set("Authorization", "Bearer "+token)
	// WHO IS ASKING (the CLI release policy §1). Two spellings on purpose: the
	// User-Agent is conventional and carries the platform tuple, and the explicit
	// header is what the server keys on because proxies and corporate middleboxes
	// rewrite User-Agent. Sent on every authed request, alongside X-Sboot-Spec
	// below, because "which versions are affected?" is step 0 of the bad-release
	// procedure and cannot be answered retroactively.
	req.Header.Set("User-Agent", fmt.Sprintf("sboot/%s (%s/%s)", version, runtime.GOOS, runtime.GOARCH))
	req.Header.Set(hdrCLIVersion, version)
	// On EVERY request, or on none (see vercelBypass). There is no subset that
	// would work: a 302 on the spec fetch is exactly as fatal as a 302 on the
	// submit, and every call this binary makes goes through this function.
	if s := vercelBypass(); s != "" {
		req.Header.Set(hdrVercelBypass, s)
	}
	return req, nil
}

// ── Vercel Deployment Protection: a TESTING affordance, never a learner one ──────
//
// A preview deployment answers 302 to any request carrying no bypass credential, so
// without this the CLI cannot talk to a preview AT ALL — the environment that exists
// to be exercised before production was untestable by the one client that matters.
// `sboot start` got the auth page instead of a workspace and nothing downstream ever
// ran. That is why the header goes on every request rather than on the interesting
// ones.
//
// A LEARNER WILL NEVER SET THIS. It is deliberately absent from `sboot --help`
// (documented in harness/README.md and docs/commands.md instead), production is not
// protected, and nothing anywhere branches on the header being present — so it
// cannot become load-bearing for a normal run. Unset, the request bytes are
// byte-identical to what they were before this existed.
//
// ONE SECRET, ONE PLACE, FOUR READERS. Same two sources as scripts/smoke.sh,
// scripts/canary-grade.sh and e2e/pages_test.go's target mode: the environment
// first, then `<state dir>/vercel-bypass` (chmod 600). Drop it in the file once and
// every probe we point at a deployment — including this binary — picks it up.
// SBOOT_STATE_DIR moves that file with the rest of the CLI's state, which is why a
// runner that relocates the state dir (canary-grade.sh does) passes the value in the
// environment instead.
//
// NEVER PRINTED. Not in --help, not in any error path, not under SBOOT_DEBUG — the
// debug line below says only that one is configured. Go itself is careful here too
// (net/http's validateHeaders: "Don't include the value in the error, because it may
// be sensitive"), and the validity check below means we never hand it a value that
// could reach that path anyway.
const hdrVercelBypass = "x-vercel-protection-bypass"

// bypassFile is read from the state dir, so it sits next to state.json in
// ~/.config/sboot — the path scripts/smoke.sh has always used.
const bypassFile = "vercel-bypass"

func vercelBypass() string {
	if v := strings.TrimSpace(os.Getenv("SBOOT_VERCEL_BYPASS")); v != "" {
		return validBypass(v, "SBOOT_VERCEL_BYPASS")
	}
	dir, err := stateDir()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, bypassFile))
	if err != nil {
		return "" // the overwhelmingly common case: there is no such file
	}
	return validBypass(strings.TrimSpace(string(b)), filepath.Join(dir, bypassFile))
}

// bypassNoted keeps the debug line to one per run rather than one per request. This
// binary has no goroutines (nothing in harness/ starts one), so a plain bool is the
// whole synchronisation story.
var bypassNoted bool

// validBypass drops anything that is not a plain one-line token. A file with a stray
// control character would otherwise be refused by net/http at send time, turning a
// misconfiguration into "connection error" on every command — and the source is named
// here, where the VALUE never is.
func validBypass(v, source string) string {
	noteOnce := func(format string, args ...any) {
		if !bypassNoted {
			bypassNoted = true
			debugf(format, args...)
		}
	}
	for _, r := range v {
		if r < 0x20 || r > 0x7e {
			noteOnce("ignoring the deployment-protection bypass from %s: not a single-line ASCII token", source)
			return ""
		}
	}
	if v != "" {
		noteOnce("sending %s (configured via %s; value not shown)", hdrVercelBypass, source)
	}
	return v
}

// send performs a request and records whatever the platform said about CLI
// versions on the way back (update.go). Every network call in this binary goes
// through it, so discovery costs zero extra round trips — the news rides on the
// request the learner was already making.
func send(c *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := c.Do(req)
	noteCLIHeaders(resp)
	if err == nil && !answeredHere(resp) {
		strayed = true
		debugf("%s was answered by another address: %s", req.URL.Path, resp.Request.URL.Host)
	}
	platformAnswered = platformAnswered || err == nil && !strayed && resp.StatusCode < 300
	if err == nil && resp.StatusCode == http.StatusUnauthorized && refusedSignIn(req, resp) {
		signInEnded = true
	}
	return resp, err
}

// strayed: a request of this process was answered by an address sboot did not ask. From then on this
// process believes nothing that would take a file, stop a run or be kept: no sign-in ended or noted
// (auth.go), no lock, no progress, no version removed (G5353). What it asked for is used, as in every
// earlier release; but a redirect to another name drops the token, so what needs her account is refused.
var strayed bool

// answeredHere: every hop of a redirect stayed on the scheme, host and port that were asked. The last
// one is not enough: a token dropped on the way out is not sent again on the way back.
func answeredHere(resp *http.Response) bool {
	at := resp.Request
	for at != nil && at.Response != nil && at.Response.Request != nil {
		from := at.Response.Request
		if from.URL.Scheme != at.URL.Scheme || !strings.EqualFold(from.URL.Host, at.URL.Host) {
			return false
		}
		at = from
	}
	return true
}

// exitWith is os.Exit plus the one thing that must happen on EVERY exit path:
// print anything the platform asked us to say. It goes last, so nothing ever
// appears between "── building" and the verdict (§1), and it goes on the failure
// paths too — a learner whose run just broke is exactly who most needs to hear
// "0.3.1 is broken, downgrade".
func exitWith(code int) {
	releaseProject()
	if bringsLab != "" {
		cmd := bringsLab
		bringsLab = "" // an exit from in there must not come back
		bringCurrentLab(cmd)
	}
	clearSignedOut()
	clearShut()
	if r := tidyAfter; r != nil {
		tidyAfter = nil
		tidyCourse(*r)
		clearShut() // that may have asked, and heard it only now
	}
	flushCLINotice()
	os.Exit(code)
}

// exitPlatform is the exit code for a run that got no verdict because the PLATFORM
// or the network failed, not because of anything on this machine (ledger C6,
// sboot-v0.17.0). Every code is part of the CLI's promise to scripts
// (the CLI release policy §0): a released binary cannot be redeployed, so a code
// never changes meaning and a new one is appended, never renumbered.
//
//	0  success: full marks, or the command did its job
//	1  a graded run that came up short (a verdict, just not a full one)
//	2  no verdict, and the fix is on this side: usage, the workspace, a missing
//	   tool, the account, or the platform REFUSING this request (a 4xx — a lock,
//	   a stale token, out-of-date tests, a CLI below the floor) — and, outside
//	   submit's upload, every network failure, as before
//	3  no verdict from `sboot submit`, and the fault is the platform's or the
//	   network's: on the upload, unreachable, timed out, a 5xx, an answer that
//	   could not be read, a grading error or an upload nothing graded; and the
//	   submit limit (429, which says when to come back) whether the preflight or
//	   the upload meets it. Re-running later is the remedy.
//
// Only `sboot submit` answers 3 so far: its upload, and its preflight's 429. Everything
// else that needs the network — including the tests fetch `submit` itself makes
// before the build on an uncached lab — still exits 2 when it fails, as every
// release before this one did.
const exitPlatform = 3

// platformAnswerCode is the exit code for an answer that carried no verdict: a
// 4xx is the platform's decision about this request, so 2 — except 429, which
// asks for the same request later, so exitPlatform with every other "try again"
// (the blind TL review, 2026-10-04). Anything else is the platform failing to
// give a verdict, so exitPlatform.
func platformAnswerCode(status int) int {
	if status == http.StatusTooManyRequests {
		return exitPlatform
	}
	if status >= 400 && status < 500 {
		return 2
	}
	return exitPlatform
}

// completedLabHint is the practice line's tail on a lab already Completed: neither
// another submit nor Complete (G1001; the platform's practice hint says the same, G1002).
const completedLabHint = "this lab is already complete; bare `sboot` names the next one"

type practiceResp struct {
	OK   bool   `json:"ok"`
	User string `json:"user"`
	Hint string `json:"hint"`
	Err  string `json:"error"`
	Lock string `json:"lock"`
}

// errPracticeOffline is reportPractice's answer under SBOOT_OFFLINE: the run was
// not sent, because the learner asked for no network at all.
var errPracticeOffline = errors.New("SBOOT_OFFLINE is set")

// errPracticeSignedOut is its answer with no sign-in: the run was not sent, so the line that says it
// stayed on her machine is true (G6885).
var errPracticeSignedOut = errors.New("not signed in")

func reportPractice(course, stage string, score, max int, passed bool, detail string, checks []localCheck) error {
	// SBOOT_OFFLINE PROMISES "no network call of its own" (`sboot --help`, the manual's
	// Offline section), and this POST was the one an offline practice run still made
	// with the platform reachable (ledger L12). Checked here, at the request, rather
	// than at the call site, so every path that records practice is covered.
	if offline() {
		return errPracticeOffline
	}
	if nobodyToTell() {
		return errPracticeSignedOut
	}
	// STRUCTURED PER-CHECK RESULTS, BESIDE THE LINES (docs/lab-page-v2.md §5,
	// 2026-09-30). `detail` stays what every released binary sends — the engine's
	// `[PASS]/[FAIL] <desc>` lines — and `checks` adds the same verdict by ID, so
	// the lab page's ticks match a row by its stable identity rather than by a
	// desc a rubric edit can reword. /api/v1 is append-only: a server that predates
	// the field ignores it, and one that reads it stores it beside the detail.
	// An `absent` row is not sent: the page then reads it as not run (unknown),
	// which is what the terminal said, instead of as a failure.
	results := make([]map[string]any, 0, len(checks))
	for _, c := range checks {
		if c.id == "" || c.absent {
			continue
		}
		results = append(results, map[string]any{"id": c.id, "pass": c.pass, "points": c.points})
	}
	body, _ := json.Marshal(map[string]any{
		"course":    course,
		"stage":     stage,
		"score":     score,
		"max_score": max,
		"passed":    passed,
		"detail":    detail,
		"checks":    results,
	})
	req, err := authedRequest("POST", apiURL()+"/api/v1/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := send(&http.Client{Timeout: 10 * time.Second}, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var r practiceResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || !r.OK {
		if r.Err != "" {
			err := &apiError{status: resp.StatusCode, msg: r.Err, lock: r.Lock}
			heardRefusal(course, stage, err)
			return err
		}
		return &apiError{status: resp.StatusCode, msg: "unexpected response"}
	}

	// In --json mode stdout is the verdict object and nothing else; the human
	// line moves to stderr with the rest of the messaging.
	w := io.Writer(os.Stdout)
	if jsonMode {
		w = os.Stderr
	}
	if passed {
		hint := r.Hint
		// After a PASSED official grade this machine knows of (G1001, #31's
		// follow-up): Complete is the step, not another submit, whatever an
		// older platform's hint still says. currentNext's url is set exactly then.
		// A lab this machine knows is Completed gets neither line (the platform's
		// own answer since G1002), whatever record of a submit it still holds. The
		// record overrides only the old submit hint: a platform that already says
		// something else (Complete, or the lab is complete) knows better than a
		// record written before the last web Complete.
		st := loadState()
		if st.isVerified(course, stage) {
			hint = completedLabHint
		} else if next, _, url := currentNext(st, course, stage); url != "" && strings.Contains(r.Hint, "sboot submit") {
			hint = "your official grade already passed, so " + next + ": " + url
		}
		fmt.Fprintf(w, "\n→ practice run recorded ✅ — %s\n", hint)
	} else {
		fmt.Fprintf(w, "\n→ practice run recorded (%d/%d) — keep going.\n", score, max)
	}
	return nil
}

// ── submit: the official, server-graded run ─────────────────────────────────────

// submissionResp is what POST /api/v1/submissions answers with, and since
// 2026-08-03 that answer IS THE VERDICT: the platform judges the capture inside
// the request that carries it, so there is nothing to wait for and nothing to poll.
//
// What used to be here: a 202 saying `status: "pending"`, then a loop that GET'd
// /api/v1/submissions/<id> every two seconds for up to five minutes while a
// separate grading worker claimed the job off a queue. The queue, the worker and
// the loop are all gone. The route still answers `pending` in exactly one case —
// the judge could not be reached at all — and that is reported rather than waited
// on, because nothing else will ever grade it.
//
// A `Shadow *shadowAssignment` field lived here too, for the Beta-1 dual run.
// Gone with the executor (D8 phase 4). An unknown JSON field is ignored, so a
// platform that still sent one would simply be un-listened-to.
type submissionResp struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Score    *int   `json:"score"`
	MaxScore *int   `json:"max_score"`
	Detail   string `json:"detail"`
	// ADDITIVE (2026-08-17, the flagship bridge — docs/ai-features.md): the submission's page, on a
	// pass whose review the platform created. Absent, submissionLink builds the same page (G6988).
	// `next_stage`, which 0.24.0 and older read when it is absent, is not read here.
	ReviewURL string `json:"review_url"`
	Err       string `json:"error"`
}

// submitCompleteLine closes a passing `sboot submit` on a lab not yet Completed
// (#168, G2690): true on every lab, with or without a code review.
const submitCompleteLine = "Open the lab page and press Complete — that's what finishes the lab."

// uploadBackoff is how long `sboot submit` waits before each RE-send of an upload
// that failed transiently (ledger C2): three attempts in all, about seven seconds
// of waiting — short beside the build and run it saves, long enough for a cold
// function or a dropped connection to come back.
var uploadBackoff = []time.Duration{2 * time.Second, 5 * time.Second}

// uploadTimeout bounds one upload attempt end to end. It sits above the
// submissions route's 60 s maxDuration plus the upload itself, so a slow but
// healthy platform answers before the CLI gives up — and a timeout is not retried.
// A var only so a test can shorten it (the C6 timeout case); nothing sets it.
var uploadTimeout = 120 * time.Second

// uploadAnswerMax caps the verdict read back from an upload. A verdict's detail is
// the grader's trimmed report, far below this; past it, the CLI says so by name.
const uploadAnswerMax = 8 << 20

// tooLargeAnswer reports the one upload failure where an answer DID come back.
func tooLargeAnswer(err error) bool {
	return err != nil && strings.Contains(err.Error(), "the platform's answer is larger than")
}

// runSubmit is a thin wrapper so the body can `return` an exit code and let its
// defers run — the run's record needs cleanup, and `os.Exit` skips defers.
func runSubmit(r repo, stage string, ga gradedArgs) {
	code := submit(r, stage, ga)
	// The repo nudge (P-21), EVERY passing submit — not once a day. A passing
	// submit is the moment there is something worth showing, which is the only
	// moment "put this on GitHub" is an offer rather than an interruption; the
	// daily throttle belongs on `test`, the loop that runs all day.
	if code == 0 {
		repoNudge(r, stage, false)
	}
	exitWith(code)
}

// reportSubmitAuthFailure is the 401 tile: both doors (`sboot login` and the
// copied-token path), and what was NOT lost. `ran` is whether a passing local run
// happened first: a 401 at the preflight comes before any build, so there is no
// run to call safe (QA WK1-C-5, G919).
func reportSubmitAuthFailure(msg string, ran bool) {
	if msg == "" {
		msg = "invalid or missing token"
	}
	fmt.Fprintf(os.Stderr, "sboot: the platform did not accept your token (401: %s).\n", serverMessage(msg))
	sayTokenWay("reconnect")
	if !ran {
		fmt.Fprintln(os.Stderr, "sboot: nothing was submitted.")
		return
	}
	fmt.Fprintln(os.Stderr, "sboot: nothing was submitted — your passing run is safe to resend.")
}

func submit(r repo, stage string, ga gradedArgs) int {
	force := ga.force
	gradedHeader("submitting", r.course, stage, "submit", ga)
	if line := welcomeAheadLine(loadState(), r, stage, ga.defaulted); line != "" {
		fmt.Fprintln(os.Stderr, painter(os.Stderr)(ansiDim, line))
	}
	// SBOOT_OFFLINE PROMISES "no network call of its own", and an official grade is
	// nothing BUT a network call: the product of a submit is the server's verdict.
	// Until 2026-10-04 (ledger G506, found beside L12) an offline submit with the
	// platform reachable uploaded and was graded. It now refuses at once, the way
	// `login` and `whoami` do (auth.go), before a build or a boot is spent on a run
	// that could only end without a verdict — the local check IS `sboot test`,
	// which needs no platform. Exit 2: the fix is on this side.
	if offline() {
		fmt.Fprintln(os.Stderr, "sboot: SBOOT_OFFLINE is set — an official grade needs the platform, so nothing was built or sent.")
		fmt.Fprintf(os.Stderr, "sboot: `sboot test %s` grades it locally; unset SBOOT_OFFLINE to submit.\n", stage)
		return 2
	}
	osDir := r.osDir()
	if st, err := os.Stat(osDir); err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "sboot: no %s/ tree at %s\n", r.treeName(), osDir)
		return 2
	}
	if tooWide(r) {
		fmt.Fprintf(os.Stderr, "sboot: %s/ is a link to a folder that holds more than your code, so sboot does not send it. Nothing was submitted. Make %s/ a folder with your code in it, then submit again.\n", r.treeName(), r.treeName())
		return 2
	}
	var pipes, left []unsent
	for _, u := range notPlain(osDir) {
		if u.mayHang() {
			pipes = append(pipes, u)
		} else {
			left = append(left, u)
		}
	}
	course := r.course
	jsonMode = ga.jsonOut

	// Before the preflight, whose nonce would age while this waits; until the verdict, whose
	// record goes into the same saved state.
	run, err := workDir(course, r.dir)
	holdProject(run, err, "submit")
	defer releaseProject()

	// Ask whether this stage is even open to us before spending a build and a boot
	// on it. Being told "finish the previous lab first" after a two-minute local
	// run is the one bad outcome the gate creates, and one cheap GET removes it.
	// Its answer also carries this run's nonce for a lab that boots with one.
	nonce, ae := submitPreflightNonce(course, stage)
	if ae != nil {
		if ae.status == http.StatusUnauthorized {
			reportSubmitAuthFailure(ae.msg, false)
			return 2
		}
		heardRefusal(course, stage, ae)
		if _, shut := planShut[course][stage]; shut && planStops(r, stage, "submit", ae) {
			return 2
		}
		fmt.Fprintf(os.Stderr, "sboot: submission rejected: %s\n", serverMessage(ae.Error()))
		// The same table as the upload's answer (C6): the platform's refusal()
		// checks the submit limit on this GET too, so a rate-limited learner meets
		// the 429 HERE, and it must exit 3 exactly as the POST's would. So does a
		// 501 (C3: a backend this deployment cannot serve), as the POST's 501 does.
		// Every other status the preflight acts on (403, 404, 410) is a 4xx
		// refusal, so 2.
		return platformAnswerCode(ae.status)
	}

	// Before the build, which may wait on one for ever: nothing said after the run would be seen.
	for _, line := range unsentNotes(r.treeName(), pipes) {
		fmt.Fprintln(os.Stderr, "sboot: note: "+line)
	}

	// The tests and the grader come from the cache; `os/` stays in the repo. Same
	// staging root `sboot test` uses, so the gate below really is the same run.
	r.copied = map[string][sha256.Size]byte{}
	run = prepare(r, stage, "submit")
	noteRan(r.course, stage)

	// ── The gate: one build, one boot, two consumers ───────────────────────────
	capturePath := freshRecord(run)
	defer func() {
		// A run that lost the project leaves the file: it may be the other run's by now (G7187).
		if projectHeld == nil || !projectHeld.lost() {
			_ = os.Remove(capturePath)
		}
	}()

	// "one run", not "one boot": since the command capture (2026-08-13) a course
	// may have nothing to boot — rust-for-kernels's evidence is `cargo test` — and this
	// line is printed for every course. The boot IS the run for the OS courses.
	// Progress narration goes to stderr (§12.2 rule 3): stdout is for the verdict.
	fmt.Fprintf(os.Stderr, "── checking %s locally first (one build, one run)\n", stage)
	st := loadState()

	// R1-7 (round-1 dogfood 2026-08-25): a bare `sboot submit` right after a
	// completion targets the NEXT lab — the current-lab default moved forward
	// the moment the previous one was verified — so a learner acting on
	// "revise and resubmit" advice grades an untouched workspace and would be
	// handed a `--force` suggestion for a lab they never started. Detect that
	// shape NOW, before this very run writes lab state and erases the
	// "untouched" evidence: stage defaulted + no local trace of it + the lab
	// before it verified. The refusal below then names both interpretations
	// instead of suggesting `--force` on starter code.
	freshDefault := ""
	if ga.defaulted && !st.hasLocalWork(course, stage) {
		freshDefault = previousVerifiedLab(st, course, stage)
	}

	res := runGraderNonce(run, course, stage, st.tierSpec(course, stage), capturePath, r.tree, nonce, r.copied)
	tidyAfter = &r
	if projectLost() {
		return 2
	}

	// THE LADDER COUNTER (the failure-guidance spec), and the decision behind it.
	//
	// A gated run COUNTS, exactly as `sboot test` does. It is the same grader, on
	// the same machine, against the same published checks, and its failures were
	// just rendered to the learner with the same ladder — so it is the same
	// evidence of being stuck, and the counter measures being stuck now. Not
	// counting it would leave a hole precisely where the gate changes behaviour:
	// a failing submit is now free, so someone will iterate with `submit`, and
	// that learner would never earn Layer 2 at all.
	//
	// A `--force` run is READ-ONLY: the tier caps are still read (guidance renders
	// at the earned tier) and nothing is written. `--force` means "I am not acting
	// on this local verdict" — either the learner disputes it or they are recording
	// a failure deliberately — and writing on that path would let a disputed
	// failure escalate a ladder, or a fluke pass erase a genuine streak. Read-only
	// makes `--force` unable to corrupt the counter by construction rather than by
	// care.
	//
	// Note this is not the rule grader.SubmitMaxTier implements. That one caps what
	// the SERVER's verdict renders, and stays at tier 1: the server has nothing
	// honest to escalate to. Local rendering is local rendering.
	if !force {
		// With the listing when the bundle has one (grade.go asks for it on this
		// path too): a not-started task's rows are left alone, and the failing set
		// leads with the current task's — the same two corrections `sboot test`
		// applies, so a run of submits does not undo them.
		st.recordRun(course, stage, run, res.checks, res.tasks)
		st.noteRunError(course, stage, res)
		// A submit that graded is a graded run for the red-stage rule too: a
		// local PASS here is how most red labs turn green (skeptic, 2026-09-23).
		if res.graded() && res.max > 0 {
			st.setLastRed(course, stage, res.score < res.max)
		}
		if err := st.save(); err != nil {
			debugf("could not save guidance state: %v", err)
		}
	}

	// Below the build's output, where she reads it. After a run that failed too: a submit that
	// builds the upload itself (kernel-in-rust) fails there on the file a link leads to (G5304).
	for _, line := range unsentNotes(r.treeName(), left) {
		fmt.Fprintln(os.Stderr, "sboot: note: "+line)
	}

	switch {
	case res.launchFailed:
		// NO CAPTURE, NO SUBMISSION — and --force does not change that (D8).
		//
		// This used to be the one thing `--force` could still do here: submit with no
		// local run at all and let the server build and boot for us. There is no
		// server-side build any more, so there is nothing on the other end to produce
		// a verdict from — a submission with no capture is refused by the platform
		// too (submissions/route.ts), and refusing here saves the round trip and gives
		// a message that can actually name the missing tool.
		//
		// `--force` keeps its real meanings: a local run whose CHECKS failed can still
		// be submitted (below), for a learner who disputes the local verdict or wants the
		// failure on the record. What it can no longer do is submit without one.
		reportSubmitGraderMissing(r, stage, res.launchErr)
		return 2
	case res.engineRefused:
		// THE ENGINE REFUSED THE RUN (G507): it exited 2 with no verdict and has
		// already said why on stderr. That is not a failed check — nothing was
		// graded — so it is neither the gate's exit 1 nor something --force can
		// send: there is no result to upload.
		fmt.Fprintln(os.Stderr, "\n── not submitted: the grading engine refused this run (its reason is above), so there is no local result to send.")
		return 2
	case res.buildFailed && force:
		// Nothing ran, so there is no capture for --force to send, and the platform
		// refuses a submission without one: her source would leave for nothing (G6980).
		reportGateFailure(stage, freshDefault, res, true)
		return 2
	case res.exitCode != 0 && !force:
		reportGateFailure(stage, freshDefault, res, false)
		return 1
	case res.exitCode != 0:
		fmt.Fprintf(os.Stderr, "\n── local check FAILED (%s) — submitting anyway (--force)\n", scoreText(res))
	default:
		fmt.Fprintf(os.Stderr, "\n── local check passed (%s)\n", scoreText(res))
	}

	fmt.Fprintf(os.Stderr, "── packaging %s/ (source only)\n", r.treeName())
	archive, packed, err := packTree(osDir, filepath.Separator)
	if err != nil {
		// Our own error, so whole: a long path stands before the reason.
		fmt.Fprintf(os.Stderr, "sboot: package: %s\n", oneLine(err.Error(), len(err.Error())))
		return 2
	}
	if len(packed) == 0 {
		fmt.Fprintf(os.Stderr, "sboot: there are no files to send in %s/. Nothing was submitted. Put your code there as files, not links, then submit again.\n", r.treeName())
		return 2
	}

	// Compared with the packed bytes, not with a second reading of the folder. An edit saved from
	// here on changes neither the grade nor what is sent.
	if name := changedSince(res.sources, packed); name != "" {
		fmt.Fprintf(os.Stderr, "sboot: %s/%s changed while sboot was running, so the result is not for the code you have now. Nothing was submitted. Save your files and run `sboot submit %s` again. If this happens again, your own build or test may be writing that file; if so, have it write to a `target/` folder instead.\n", r.treeName(), serverMessage(name), cmp.Or(labNumber(stage), stage))
		return 2
	}

	// THE UPLOAD IS THE EVIDENCE, not a request for one (D8). The capture is the
	// machine state of the boot whose verdict the learner just watched, and the
	// server judges THOSE bytes against the private rubric — so it travels with the
	// submission rather than chasing it afterwards under a nonce. The source goes
	// too, unchanged: 66 of the rubric's checks are read from it.
	//
	// Without it nothing is sent, --force or not: the platform refuses such an upload, and its answer sent
	// her to `sboot test`, which passed each time (G7187).
	capture := readRecord(capturePath)
	// Asked after the read, not before: another run takes the project before it writes a record, so if
	// these bytes are another run's, the project is lost by now. And before `capture == nil`: that line
	// would blame her disk for a record the other run removed.
	if projectLost() {
		return 2
	}
	if capture == nil {
		fmt.Fprintf(os.Stderr, noRecordOfTheRun, nearestFolder(filepath.Dir(recordPath(run))))
		return 2
	}
	body, contentType, err := submitBody(archive, capture)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: package: %s\n", serverMessage(err.Error()))
		return 2
	}

	url := fmt.Sprintf("%s/api/v1/submissions?course=%s&stage=%s", apiURL(), course, stage)

	// THE UPLOAD IS RETRIED, THE RUN IS NOT (ledger C2). By this line the build and
	// the run are spent and the local check passed; a 502 from a cold function or a
	// dropped connection used to throw all of that away with one line, and the only
	// way forward was the whole build again. So a transient failure re-sends the
	// SAME bytes, a few seconds apart.
	//
	// Re-sending is safe because the platform derives the submission's idempotency
	// key from the request itself — user, lab, spec, archive and capture (ledger L22,
	// lib/idempotency.ts) — so an attempt that timed out here but was judged there
	// comes back as the original row, never a second one.
	//
	// Only FAST transient failures are retried: a refused or reset connection, an
	// answer cut off mid-body, or a 5xx other than 501 (a deployment that cannot
	// serve this backend, which no retry changes). Every 4xx is the platform's
	// decision — a spec skew, a lock, the submit limit with its Retry-After window —
	// and is reported at once. A request that ran into OUR timeout is not retried
	// either: on a slow uplink every attempt would time out the same way, three
	// full uploads later, and a slow platform may still be grading the first one.
	var (
		resp     *http.Response
		respErr  error
		raw      []byte
		attempts int
		timedOut bool
	)
	for attempt := 1; ; attempt++ {
		attempts = attempt
		req, err := authedRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
			return 2
		}
		req.Header.Set("Content-Type", contentType)
		// SPEC SKEW (the CLI release policy §6). Which tests produced the verdict the
		// learner is about to see? Under the retired `server` backend the answer could
		// not change the grade — the runner rebuilt and rebooted with the in-repo rubric
		// — but the capture above was produced with THIS spec's script, settle marker and
		// timeout, so a stale one is judged against another run's criteria. The server
		// compares this against lib/spec.ts `specStamp` and refuses a mismatch by name
		// (409), which is the whole reason the header exists.
		if s, ok := cachedSpec(course); ok {
			req.Header.Set("X-Sboot-Spec", course+"@"+s.version)
		}
		// The client timeout sits above the route's own 60 s maxDuration plus the
		// upload itself, so a slow-but-healthy platform answers before we give up.
		resp, respErr = send(&http.Client{Timeout: uploadTimeout}, req)
		why := ""
		raw = nil
		refusedRedirect, tooLarge := false, false
		switch {
		case respErr != nil && resp != nil:
			// Only a refused redirect returns both: not transient, not retried.
			resp.Body.Close()
			refusedRedirect = true
		case respErr == nil:
			raw, respErr = io.ReadAll(io.LimitReader(resp.Body, uploadAnswerMax+1))
			resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusRequestEntityTooLarge:
				// The status is the answer. The body may be anything, from us or from
				// the host's edge, whole or cut off (reportTooLarge).
				respErr = nil
			case respErr == nil && len(raw) > uploadAnswerMax:
				// Named, rather than a decode error that reads as a broken platform.
				respErr = fmt.Errorf("the platform's answer is larger than %d bytes", uploadAnswerMax)
				tooLarge = true
			// 501: this deployment cannot serve the backend. 504: the function already
			// ran its full 60 s, so a re-send would only land on the row still marked
			// running. Neither is changed by trying again.
			case respErr == nil && resp.StatusCode >= 500 &&
				resp.StatusCode != http.StatusNotImplemented && resp.StatusCode != http.StatusGatewayTimeout:
				why = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
		}
		if respErr != nil {
			var te interface{ Timeout() bool }
			if errors.As(respErr, &te) && te.Timeout() {
				timedOut = true
			} else if !refusedRedirect && !tooLarge {
				why = respErr.Error()
			}
		}
		if why == "" || attempt == len(uploadBackoff)+1 {
			if refusedRedirect {
				respErr = fmt.Errorf("the upload was redirected and the redirect was not followed: %w", respErr)
			}
			break
		}
		wait := uploadBackoff[attempt-1]
		fmt.Fprintf(os.Stderr, "── upload failed (%s) — sending the same run again in %s (attempt %d of %d)\n",
			serverMessage(why), wait, attempt+1, len(uploadBackoff)+1)
		time.Sleep(wait)
	}
	// Said once, on every way the upload can finally fail. It must not claim that
	// nothing was recorded: an attempt can reach the platform, be graded, and lose
	// only its answer on the way back. What IS true is the recovery — the same
	// work re-submitted lands on that row (L22) instead of being graded twice.
	//
	// "Usually", because a re-run makes a new capture and only byte-identical work
	// is recognised as a repeat (lib/idempotency.ts): a lab whose output varies run
	// to run is graded again.
	gaveUp := func() {
		fmt.Fprintf(os.Stderr, "sboot: no grade came back (%d attempt(s)). Your local check passed.\n", attempts)
		fmt.Fprintf(os.Stderr, "sboot: an upload may still have reached the platform and been graded — %s\n", gradeOnLabPage(course, stage))
		fmt.Fprintf(os.Stderr, "sboot: otherwise run `sboot submit %s` again: it builds and runs first, then uploads, and the same work usually lands on an existing grade instead of being graded again.\n", stage)
	}
	if respErr != nil {
		switch {
		case timedOut:
			fmt.Fprintf(os.Stderr, "sboot: the platform did not answer in time (%v)\n", respErr)
		case tooLargeAnswer(respErr):
			fmt.Fprintf(os.Stderr, "sboot: the platform answered, but %v — %s\n", respErr, gradeOnLabPage(course, stage))
			return exitPlatform
		case resp == nil:
			fmt.Fprintf(os.Stderr, "sboot: could not reach the platform (%v)\n", respErr)
		default:
			fmt.Fprintf(os.Stderr, "sboot: could not read the platform's answer (HTTP %d: %v)\n", resp.StatusCode, respErr)
		}
		gaveUp()
		// Unreachable, timed out, cut off, or a redirect loop: no answer at all,
		// which is never something on this machine to fix (C6).
		return exitPlatform
	}
	var created submissionResp
	err = json.Unmarshal(raw, &created)
	if err != nil || created.ID == "" || resp.StatusCode == http.StatusRequestEntityTooLarge {
		failed := resp.StatusCode >= 500 && resp.StatusCode != http.StatusNotImplemented
		unreadable := false
		switch {
		case resp.StatusCode == http.StatusUnauthorized:
			reportSubmitAuthFailure(created.Err, true)
		case failed && created.Err != "":
			fmt.Fprintf(os.Stderr, "sboot: the platform failed: %s (HTTP %d)\n", serverMessage(created.Err), resp.StatusCode)
		case resp.StatusCode == http.StatusRequestEntityTooLarge:
			unreadable = serverMessage(created.Err) == ""
			reportTooLarge(r, stage, created.Err, len(archive), len(capture))
		case created.Err != "":
			fmt.Fprintf(os.Stderr, "sboot: submission rejected: %s (HTTP %d)\n", serverMessage(created.Err), resp.StatusCode)
		default:
			fmt.Fprintf(os.Stderr, "sboot: unexpected response (HTTP %d)\n", resp.StatusCode)
			unreadable = true
		}
		switch {
		case failed:
			gaveUp()
		case attempts > 1:
			// A refusal after a failed attempt — the submit limit, most likely, which
			// the platform checks before it looks for a repeat — may be hiding a grade
			// that earlier attempt already earned.
			fmt.Fprintf(os.Stderr, "sboot: an earlier attempt failed partway and may have been graded — %s\n",
				gradeOnLabPage(course, stage))
		}
		// An answer this binary cannot read may leave the learner with nothing to act on
		// (an edge's own 413, a proxy's page, a 200 with no submission in it), so the
		// learner is told where to send what they saw — last, after any recovery line
		// (plan.md "A learner can reach us", sprint 1 item 8b; ledger G571).
		if unreadable {
			fmt.Fprintf(os.Stderr, "sboot: if this keeps happening, email %s with the command you ran and what it printed.\n", contactEmail)
		}
		// A 4xx is a refusal (2); a 5xx, a 501 or a 2xx with no submission in it is
		// the platform failing to answer (3). C6.
		return platformAnswerCode(resp.StatusCode)
	}
	fmt.Fprintf(os.Stderr, "── submitted (%d KB) — graded on the server\n", len(body)/1024)
	if ga.jsonOut {
		out := map[string]any{
			"command": "submit", "course": course, "stage": stage,
			"id": created.ID, "status": created.Status,
			"score": deref(created.Score), "max_score": deref(created.MaxScore),
		}
		// Additive, mirroring the wire: absent when the platform sent none.
		if created.ReviewURL != "" {
			out["review_url"] = created.ReviewURL
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	}

	// THE VERDICT IS ALREADY IN `created`. The platform judges the capture inside
	// the request that carried it, so there is no queue to wait behind and nothing
	// to poll — the five-minute deadline, the `.`/`!` progress dots and the Ctrl-C
	// window they created are all gone with the runner that made them necessary.
	//
	// The verdict is DATA: stdout (except under --json, where stdout is the one
	// JSON object and the human rendering joins the messaging on stderr).
	vw := io.Writer(os.Stdout)
	if ga.jsonOut {
		vw = os.Stderr
	}
	if created.Detail != "" {
		fmt.Fprintln(vw)
		// The server's verdict detail quotes the learner's own run back —
		// including command lines and paths in the STAGING spelling (`os/…`).
		// Same display rule as the local run (retree.go, F00-1): rewrite at the
		// terminal, a no-op for every course whose tree is `os`.
		fmt.Fprintln(vw, indent(retreeText(created.Detail, run, r.tree), "  "))
	}
	// The links again, where they may be why: the server can say only that a file is missing.
	besideScore := func() {
		if line := unsentWhy(r.treeName(), left); line != "" && deref(created.Score) < deref(created.MaxScore) {
			fmt.Fprintln(vw, "     "+line)
		}
	}
	switch created.Status {
	case "passed":
		// A PASS IS SUBMITTED, NOT COMPLETE (docs/ai-features.md; ux-plan §6): the lab is
		// finished by the Complete button on the submission's page, so this print must not claim
		// completion and the CLI must not mark the stage verified (the server hasn't; the next
		// online status read is truth). One way for every pass (G6988): the answer carries no
		// review_url when the review row could not be written or read, and Complete asks for a
		// passing submission, not for a review.
		fmt.Fprintf(vw, "\n  ✅ official grade: %d/%d — recorded\n", deref(created.Score), deref(created.MaxScore))
		besideScore()
		// Through the same submissionLink the fail path uses (R2R-7): with a
		// ReviewURL present it IS the server's URL — one mechanism, both verdicts.
		fmt.Fprintf(vw, "  Submitted → %s\n", submissionLink(created.ReviewURL, course, stage, created.ID))
		// A LAB ALREADY COMPLETED has no Complete button on that page (QA DC1025-1,
		// G1720): a resubmit of a Completed lab said "press Complete there — that's
		// what finishes the lab" under a review page reading `[ lab complete ]`. The
		// submission answer does not carry the stage's completed state, so the
		// question goes to what this machine knows: the cached progress first, and
		// when that does not say Completed, the completions answer bare `sboot`
		// reads (courseProgress: one GET, 10 s, best-effort — on any failure the
		// cache stands, and the cache not saying Completed means the Complete line,
		// as before). The same tail `sboot test` gives a Completed lab (G1001).
		// Asked before the run too, answered or not: once more, for 3 s at most. The
		// platform has just answered with the grade, so an earlier silence is out of
		// date, and "press Complete" on a Completed lab is wrong (G6982).
		done := st.isVerified(course, stage)
		if !done {
			if completionsAsked[course] {
				defer func(d time.Duration) { completionsTimeout = d }(completionsTimeout)
				completionsTimeout = lockTimeout
			}
			courseProgress(st, course)
			done = st.isVerified(course, stage)
		}
		if done {
			fmt.Fprintf(vw, "  %s\n", completedLabHint)
			// No submitted record: a Completed lab is past Complete (mergeSync's
			// rule, which drops one for every verified stage). Tidiness — every
			// reader checks isVerified first — but the cache stays truthful (G1720).
			if err := st.save(); err != nil {
				debugf("could not save state: %v", err)
			}
			return 0
		}
		// One line for every lab (#168, UX-KIR-7): "read your review, then press
		// Complete there" was false on a lab with no code review (kernel-in-rust
		// 00-welcome, whose page says "Lab 00 has no code review."), and the
		// submission answer cannot tell the two apart — the server sends
		// review_url for a pass with a review row AND for a stage that grades no
		// learner code (submission-view.ts), the same field either way, and B3
		// ruled a new /api/v1 field too large. So the line names no review: the
		// "Submitted →" line above it is the link (G2690).
		fmt.Fprintln(vw, "  "+submitCompleteLine)
		// And bare `sboot` must say the same thing next, offline included: this
		// stage is submitted, not verified (G972/G994). The next online answer
		// that carries `passed_submissions` replaces the record.
		score := ""
		if deref(created.MaxScore) > 0 {
			score = fmt.Sprintf("%d/%d", deref(created.Score), deref(created.MaxScore))
		}
		st.markSubmitted(course, stage, score, submissionLink(created.ReviewURL, course, stage, created.ID))
		if err := st.save(); err != nil {
			debugf("could not save state: %v", err)
		}
		return 0
	case "failed":
		fmt.Fprintf(vw, "\n  ❌ official grade: %d/%d\n", deref(created.Score), deref(created.MaxScore))
		besideScore()
		// F06-2 (rust-for-beginners dogfood 2026-08-24): the failing verdict gets the
		// same pointer a passing one gets. The learner who just recorded a
		// failure on purpose — possibly because they suspect the grader — is the
		// one who most needs the web review/Stuck? surface, and was the one who
		// got no link. The row exists (a failed submission is deep-linkable on
		// the stage page's stepper by id); the server only sends `review_url` on
		// a pass, so when it sent none submissionLink builds the same page's URL
		// from what this side already knows — on the API origin, the deployment
		// that holds the row (R2R-7: this used to be siteURL(), which pointed a
		// local dev's failure at a production page that could not exist).
		if link := submissionLink(created.ReviewURL, course, stage, created.ID); link != "" {
			fmt.Fprintf(vw, "  Recorded → %s\n", link)
			// The page holds the score and which checks failed; why they failed is only
			// in the detail printed above (G7249).
			fmt.Fprintln(vw, "  the lab page marks the checks that failed, under Grading")
		}
		// Both runs graded the same checks (D1, D3). What can differ is the upload: it is
		// packed after the run, so a file saved in between is sent as saved (G7249). The
		// words are true of every cause, because this binary must not choose by the
		// server's sentence: it would then match that wording for ever.
		if res.exitCode == 0 && !res.launchFailed {
			fmt.Fprintln(vw, "     Your run passed here and failed on the server. A file in your project may")
			fmt.Fprintln(vw, "     have changed while `sboot submit` ran. Follow any step the lines above")
			fmt.Fprintln(vw, "     give, then submit again and save nothing until it finishes:")
			fmt.Fprintf(vw, "       sboot submit %s\n", stage)
			fmt.Fprintf(vw, "     If the server fails it again, please email %s with\n", contactEmail)
			fmt.Fprintln(vw, "     what both runs printed.")
		}
		return 1
	case "error":
		fmt.Fprintln(vw, "\n  ⚠ grading error on the server — please retry; if it persists, report it.")
		return exitPlatform
	default:
		// `pending` or `running`: the platform accepted the upload and could not
		// grade it — the judge was unreachable, errored, or this deployment has none
		// configured. NOTHING WILL PICK IT UP LATER; there is no queue and no worker.
		// So this says so immediately instead of implying a wait, which is the whole
		// difference from the old poll loop: that one printed dots for five minutes
		// and then "still pending — check the dashboard later".
		//
		// Re-running the command is the right advice and costs nothing extra: the
		// same work carries the same idempotency key, so a retry lands on this same
		// submission rather than creating a second one.
		fmt.Fprintln(vw, "\n  ⚠ your work was uploaded, but nothing graded it. This is a problem on our")
		fmt.Fprintln(vw, "     side, not with your code — nothing about your submission was judged.")
		fmt.Fprintf(vw, "     Run `sboot submit %s` again in a few minutes. If it happens twice in a\n", stage)
		fmt.Fprintln(vw, "     row the grading service is down, and re-submitting will not help.")
		return exitPlatform
	}
}

// scoreText renders the local run's score, or says so when there is none — an
// xtask too old for `--protocol` whose human output we also failed to scrape.
func scoreText(res graderRun) string {
	if res.max <= 0 {
		return "no score reported"
	}
	return fmt.Sprintf("%d/%d", res.score, res.max)
}

// reportGateFailure explains a submit that was stopped by the local check.
//
// It deliberately adds almost nothing: the grader has already streamed every
// failing check and its guidance to this terminal, and repeating that would be a
// second place for the never-echo-the-rubric rule to be got wrong. The only facts
// the grader cannot know are that nothing was submitted, and how to override.
//
// freshDefault is non-empty when this run graded a DEFAULTED stage the learner
// has never touched on this machine, right after completing the lab before it
// (R1-7 — main.go's submit gate computes it before the run writes state). In
// that shape the failing checks are the starter stubs, "fix these first" is
// wrong, and a `--force` suggestion would invite recording a forced 0/N on an
// unstarted lab — so the copy names both interpretations, explicitly, instead.
//
// force: she asked with --force. That changes the answer to a failed build alone; a run
// whose checks failed does not come here with it.
func reportGateFailure(stage, freshDefault string, res graderRun, force bool) {
	// A build that stopped at a failed download (sprint 23 #348) did not fail a check:
	// nothing to fix, no capture to force, and one command to type. Before the fresh
	// default below, which says "This graded": the next run, with the file, says it.
	if res.downloadFailed {
		fmt.Fprintln(os.Stderr, "\n── not submitted: the local check could not finish without that download")
		fmt.Fprintln(os.Stderr, "   No submission was created and nothing was sent.")
		fmt.Fprintf(os.Stderr, "   Check your connection, then run: sboot submit %s\n", stage)
		return
	}
	// Any other failed build: no check ran and there is nothing to force (G6980; the
	// product manager's words). The answers below that also fit one come first: a next lab nobody
	// touched, a clang that failed its try, a C tool or a linker that is not here.
	noLinker := res.buildFailed && missingLinker(hostOS, res.buildOut)
	if res.buildFailed && freshDefault == "" && !noLinker && !res.clangFailed && len(res.missingTools) == 0 {
		why := "so no check ran"
		if force {
			why = "so there is no run for --force to send"
		}
		fmt.Fprintf(os.Stderr, "\n── not submitted: the build failed, %s\n", why)
		fmt.Fprintln(os.Stderr, "   No submission was created and nothing was sent.")
		fmt.Fprintf(os.Stderr, "   When it builds, run: sboot submit %s\n", stage)
		if !force { // a --force run is not recorded: the hint would answer for an older one
			fmt.Fprintf(os.Stderr, "   Stuck on an error? sboot hint %s\n", stage)
		}
		return
	}
	fmt.Fprintf(os.Stderr, "\n── not submitted: the local check did not pass (%s)\n", scoreText(res))
	if freshDefault != "" {
		fmt.Fprintf(os.Stderr, "   This graded %s — your current lab, which has no work on this machine\n", stage)
		fmt.Fprintf(os.Stderr, "   yet: a bare `sboot submit` moved on when %s completed.\n", freshDefault)
		fmt.Fprintln(os.Stderr, "   No submission was created and nothing was sent. Say which you meant:")
		fmt.Fprintf(os.Stderr, "     resubmit lab %s:  sboot submit %s\n", labNumber(freshDefault), freshDefault)
		fmt.Fprintf(os.Stderr, "     start lab %s:     work through its brief, then sboot test %s\n", labNumber(stage), stage)
		return
	}
	if res.clangFailed {
		fmt.Fprintln(os.Stderr, clangFailedGate)
		fmt.Fprintf(os.Stderr, "   no submission was created and nothing was sent. Once that is fixed: sboot test %s, then submit.\n", stage)
		return
	}
	if len(res.missingTools) > 0 {
		fmt.Fprintln(os.Stderr, "   The build did not find "+strings.Join(res.missingTools, " or ")+" on this machine (what to install is above);")
		fmt.Fprintf(os.Stderr, "   no submission was created and nothing was sent. Once that is installed: sboot test %s, then submit.\n", stage)
		return
	}
	// A build that died on a MISSING LINKER is not "these" to fix, and there is
	// no capture to force (skeptic, 2026-09-23): the rung above already named
	// the install, so say only that the gate waits for it.
	if noLinker {
		fmt.Fprintln(os.Stderr, "   The build never got past your machine's missing linker (the install line is above);")
		fmt.Fprintf(os.Stderr, "   no submission was created and nothing was sent. Once it is installed: sboot test %s, then submit.\n", stage)
		return
	}
	fmt.Fprintln(os.Stderr, "   `sboot submit` grades the same checks you just ran, so fix these first —")
	fmt.Fprintln(os.Stderr, "   no submission was created and nothing was sent.")
	fmt.Fprintf(os.Stderr, "   Think the local grader is wrong, or want this failure on the record?\n")
	fmt.Fprintf(os.Stderr, "     sboot submit %s --force\n", stage)
}

// submitPreflightNonce asks the platform whether it would accept a submission
// for this stage, before the gate spends a build and a boot on one it will refuse.
//
// DELIBERATELY PERMISSIVE: this is an optimisation, not a gate. Only an explicit
// refusal counts (a 501 with an `error` is one: C3); offline, any other 5xx, or a
// platform too old to answer GET here all
// return nil and the normal path continues, where the POST is still what decides.
// `sboot submit` must never start refusing because of a network blip, and the
// local check itself works with no network at all.
//
// It also returns the run's NONCE, when the platform
// issued one (2026-10-16, kernel-in-rust CONTRACT §A.2; ledger `G977`): the
// additive `nonce` field of the preflight's `{ ok: true }`, 32 lowercase hex
// characters. Anything else — no field, an older platform, a malformed value, no
// answer at all — is "", and the run then boots with a nonce the engine draws
// itself, which the platform refuses by name for a rubric that needs one. Only a
// 200 is read for it: a refusal carries no nonce.
func submitPreflightNonce(course, stage string) (string, *apiError) {
	// SBOOT_OFFLINE promises "no network call of its own", and this call is the
	// easiest one to honor it with: it is an optimisation, and skipping it just
	// means the POST decides. (Unreachable since 2026-10-04: submit refuses under
	// SBOOT_OFFLINE before it gets here, G506. Until then this said the POST would
	// decide by failing to send, which was only true on a machine really offline.)
	if offline() {
		return "", nil
	}
	url := fmt.Sprintf("%s/api/v1/submissions?course=%s&stage=%s", apiURL(), course, stage)
	req, err := authedRequest("GET", url, nil)
	if err != nil {
		debugf("preflight: %v", err)
		return "", nil
	}
	resp, err := send(&http.Client{Timeout: 10 * time.Second}, req)
	if err != nil {
		debugf("preflight: %v", err)
		return "", nil
	}
	defer resp.Body.Close()
	var r struct {
		Err       string `json:"error"`
		RenamedTo string `json:"renamed_to"`
		Nonce     string `json:"nonce"`
		Lock      string `json:"lock"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		if r.Err == "" {
			r.Err = "refused"
		}
		return "", &apiError{status: resp.StatusCode, msg: r.Err, lock: r.Lock}
	case http.StatusGone:
		// A RENAMED COURSE (410 Gone, lib/api-gate.ts renamedResponse). On this route
		// it can mean nothing else: the workspace's `course = "…"` names an id that
		// was retired, and the platform has named its successor. Refusing here is the
		// whole value of the preflight — the POST says the same sentence, but only
		// after the gate has spent a build and a boot on tests that are frozen.
		//
		// Structural like harness/cache.go's branch: `renamed_to` is what decides, so
		// the two ends are never coupled through prose. An older platform sends no
		// such body on this route and cannot reach this case with either field set,
		// which keeps the "deliberately permissive" promise above intact.
		if r.RenamedTo != "" || r.Err != "" {
			msg := r.Err
			if msg == "" {
				msg = fmt.Sprintf("this course was renamed to %q — edit course = %q in your workspace's sboot.toml", r.RenamedTo, r.RenamedTo)
			}
			return "", &apiError{status: resp.StatusCode, msg: msg, renamedTo: r.RenamedTo}
		}
	case http.StatusNotFound:
		// 404 is ambiguous in a way the others are not: it is our "unknown course or
		// stage", but it is also what some deployments answer for a route that has no
		// GET handler. Refuse only when the body says why — an empty 404 falls through
		// to the POST rather than making a working submit stop working.
		if r.Err != "" {
			return "", &apiError{status: resp.StatusCode, msg: r.Err}
		}
	case http.StatusNotImplemented:
		// A STAGE THIS DEPLOYMENT CANNOT GRADE (ledger C3, 2026-11-07): its
		// verification config assigns a backend nothing here serves, and the
		// platform's preflight now says so with the POST's own 501 and sentence
		// (submissions/route.ts backendRefusal). Refusing here is the value of the
		// preflight: the POST would refuse the same submission, but only after the
		// gate had spent a full build and boot on it. Exits 3 like the POST's 501
		// (platformAnswerCode): no verdict, and the fault is on the platform's side.
		//
		// Only with an `error`, like the 404 above: a bare 501 is what some proxy or
		// an older deployment could answer for a verb it does not route, and that
		// must keep falling through to the POST rather than stop a working submit.
		// A platform before the C3 fix never answers this route with a 501, so the
		// "deliberately permissive" promise above holds against every one of them.
		if r.Err != "" {
			return "", &apiError{status: resp.StatusCode, msg: r.Err}
		}
	case http.StatusOK:
		labOpen[course+"/"+stage] = true
		if validNonce(r.Nonce) {
			return r.Nonce, nil
		}
	}
	return "", nil
}

// validNonce is the engine's own rule (grader/nonce.go ValidNonce), restated here
// because harness/ links nothing of the engine's: 32 lowercase hex characters.
// The value goes on the engine's command line, so the CLI passes nothing else.
func validNonce(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// submitBody packs a submission: the source tarball, and the capture of the boot
// the gate just judged.
//
// MULTIPART, and only when there is a capture. The tarball is byte for byte the one
// this CLI has always uploaded — it is now a named part next to the capture, because
// the server judges the capture and reads the source, and one request that either
// wholly succeeds or wholly fails leaves no half-submitted state to reason about.
// With no capture the body would be the raw tarball, as before D8, and the platform refuses that:
// submit stops before it gets here (noRecordOfTheRun).
func submitBody(archive, capture []byte) (body []byte, contentType string, err error) {
	if capture == nil {
		return archive, "application/gzip", nil
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, part := range []struct {
		field, filename string
		data            []byte
	}{
		{"archive", "os.tar.gz", archive},
		{"capture", "capture.json", capture},
	} {
		f, err := w.CreateFormFile(part.field, part.filename)
		if err != nil {
			return nil, "", err
		}
		if _, err := f.Write(part.data); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// recordPath is where the engine writes a submitted run's record (its capture): sboot's own folder, beside
// verdict.lbx. Not the folder for temporary files: a run can pass without that one (G7187).
func recordPath(run string) string { return filepath.Join(run, "build", "submit-record.json") }

// freshRecord is recordPath with no earlier run's record there. "" when one could not be removed: the
// engine is then asked for none, and submit stops, for an old record must never go up as this run's.
func freshRecord(run string) string {
	p := recordPath(run)
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ""
	}
	return p
}

// noRecordOfTheRun is what `sboot submit` prints when the engine graded the run and left no record of it,
// or none that can be read. Permanent with sboot-v0.25.0, word for word (the CLI release policy); the PM's words.
const noRecordOfTheRun = "sboot: Nothing was submitted: sboot could not keep its record of the run above, which it sends with your code. " +
	"This is not about your code, and the result of the local check above still stands. " +
	"The record goes in the folder `%s`. Its disk may be full, or you may not have permission to write there. " +
	"Free some space, or make that folder writable. Then run the same `sboot submit` command again.\n"

// nearestFolder is dir, or the first folder above it that is there: one she can find.
func nearestFolder(dir string) string {
	for {
		up := filepath.Dir(dir)
		if st, err := os.Stat(dir); (err == nil && st.IsDir()) || up == dir {
			return dir
		}
		dir = up
	}
}

// readRecord is readCapture; a test makes one during which another run takes the project.
var readRecord = readCapture

// readCapture returns the gate's capture, or nil if there isn't a whole one. The engine writes it in place,
// so a disk that fills leaves its first part, which the server's judge cannot read (G7187).
func readCapture(path string) []byte {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil || !json.Valid(b) {
		return nil
	}
	return b
}

// ── start: create the learner's workspace ───────────────────────────────────────
//
// What lands here is ONLY the learner's half — their source tree, the build config,
// and the four files this command writes itself (sboot.toml, LICENSE, .gitignore,
// README.md). The tests and the grading engine go to the cache in the same run, so
// the learner ends up ready to grade without ever having had our harness inside
// their repo.
//
// Both destinations are printed, because two directories is only a support burden if
// nobody says where they are.
//
// ── LOCAL ONLY, SINCE 2026-09-02 (P-21) ────────────────────────────────────────
//
// This command no longer touches GitHub. It unpacks, runs `git init` INSIDE the
// folder, settles the git identity, makes the first commit, and prints one line
// naming `sboot repo`. Everything that can fail on a network, a missing gh, a
// browser login or a password prompt now lives in that command, which nobody has
// to run — see concierge.go's header for why the boundary moved.
//
// ── AND IT REPAIRS RATHER THAN REFUSING (P-16) ─────────────────────────────────
//
// A workspace that already has a valid sboot.toml is RE-FETCHED, not rejected: the
// missing pieces come back, a learner file is never overwritten, and the command
// says what it repaired. That is the answer to a download that died half way, which
// used to leave a half-tree the learner could only fix with `rm -rf` — a command
// nobody should have to type over their own work. A non-empty directory with NO
// sboot.toml is still refused: it is not ours, and we do not know what is in it.
func runStart(course, dirFlag string, yes bool) {
	// SBOOT_OFFLINE promises "no network call of its own", and a start is a download
	// (QA WK1-C-2, G916): the manifest call below already respected the switch and
	// fell through, the workspace download did not. Refused at once, before a
	// folder is made, the way G506 refuses a submit and auth.go a login.
	if offline() {
		fmt.Fprintln(os.Stderr, "sboot: SBOOT_OFFLINE is set — starting a course downloads it, so nothing was fetched or created. Unset it and retry.")
		exitWith(2)
	}
	// Ask the platform before anything lands on disk: a signed-out learner is
	// answered here, and the title and first lab come from the manifest. The
	// folder's name does not depend on it (`sourceboot-<course>`, workspaceName).
	title, firstStage, firstTitle, specTree := courseShape(course, nil)
	m, err := fetchManifest(course)
	// A course that runs inside WSL2 stops a native Windows start HERE — after the
	// one request that asks, before a folder, a download or a toolchain line
	// (D-WINDOWS-2, sprint 8 #112; wsl2.go). The manifest is the platform's word;
	// when it gave none (a course this account cannot open yet, a network error,
	// signed out), the catalog is asked once, on Windows only, and its cache after
	// that, so a signed-in learner is not sent to an access refusal first only to
	// be told about WSL2 after it. With the private-beta door up a signed-out
	// caller's catalog is `{"private_beta":true}` (no field), so a signed-out start
	// is told to log in first and meets the WSL2 line once signed in (G2282).
	if hostOS == "windows" {
		mode := ""
		if err == nil {
			mode = m.Windows
		} else {
			st := loadState()
			cs, _ := catalog(st)
			saveQuietly(st)
			mode = catalogWindowsMode(cs, course)
		}
		if wsl2Stops(mode) {
			reportWSL2(os.Stderr, course, "nothing was fetched or created")
			exitWith(2)
		}
	}
	if err == nil {
		title, firstStage, firstTitle, specTree = courseShape(course, m)
	} else if e, ok := err.(*apiError); ok && e.status == http.StatusUnauthorized {
		// `sboot start` is the FIRST command anyone runs, so this is the expected
		// first failure rather than an edge case, and it is answered here — before a
		// directory is created — instead of after a failed download.
		fmt.Fprintf(os.Stderr, "sboot: %s\n", e.msg)
		reportSignedOut("sboot start " + course)
		exitWith(2)
	} else {
		debugf("manifest not fetched before start: %v", err)
	}

	dest := dirFlag
	if dest == "" {
		dest = workspaceName(course)
	}
	// Standing IN a workspace for this course is the same question as pointing at
	// one: repair it, rather than nesting a second copy inside it.
	if dirFlag == "" && courseFromManifest(".") == course {
		dest = "."
	}

	switch {
	case courseFromManifest(dest) != "":
		if have := courseFromManifest(dest); have != course {
			fmt.Fprintf(os.Stderr, "sboot: ./%s is a workspace for %q, not %q.\n", dest, have, course)
			fmt.Fprintf(os.Stderr, "sboot: pick another folder: sboot start %s --dir <name>\n", course)
			exitWith(2)
		}
		repairStart(course, dest, firstStage, yes, err)
		return
	case dirNonEmpty(dest):
		fmt.Fprintf(os.Stderr, "sboot: ./%s already exists and is not empty — and it is not a %s workspace.\n", dest, brandName)
		fmt.Fprintf(os.Stderr, "sboot: unpack somewhere else:  sboot start %s --dir <name>\n", course)
		fmt.Fprintf(os.Stderr, "sboot: already have this course somewhere? cd into it, or `sboot resume <path>`.\n")
		exitWith(2)
	}

	// A fresh copy, on a machine that knows where this course's work was: say so
	// first, with the way back (dogfood D3, G595/G596). A notice, not a refusal —
	// a second copy is sometimes what the learner wants.
	startNotice(course, dest)

	fmt.Printf("── fetching the %s starter tree\n", course)
	// UNPACK BESIDE THE DESTINATION, THEN MOVE IT IN. A download that dies half way
	// used to leave a partial tree in ./<course> that the NEXT `sboot start` then
	// refused as "not empty" — ledger C5, i.e. one flaky connection between a
	// learner and an unrecoverable first five minutes. Staging makes the failure
	// leave nothing at all behind, which is a better answer than any message.
	//
	// NOTHING IS WRITTEN ON A GUESS (G6660, G6661). With no manifest yet, one answer was lost.
	// The folder's name and what the README may claim are the manifest's to say, so it is asked
	// for once more, and without it nothing stays on disk. Asked BEFORE the staging folder is
	// made: a Ctrl-C in this wait then has nothing to leave behind (G6664). Without it the starter is
	// not asked for: the platform counts that download as a course started (G6889). Both routes have
	// one gate, so a refusal says here what it would say there.
	if m == nil {
		if m, err = fetchManifest(course); err != nil {
			if e, answered := err.(*apiError); !answered {
				err = fmt.Errorf("could not reach the platform (%w)", err)
			} else if e.noSentence {
				e.msg = fmt.Sprintf("HTTP %d", e.status)
			}
			reportWorkspaceFailure(course, err)
			exitWith(2)
		}
		if wsl2Stops(m.Windows) { // the check above had only the catalog to go by (G6663)
			reportWSL2(os.Stderr, course, "nothing was fetched or created")
			exitWith(2)
		}
		title, firstStage, firstTitle, specTree = courseShape(course, m)
	}
	stagedDir, err := os.MkdirTemp(filepath.Dir(absOr(dest)), ".sboot-start-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: could not create a working directory next to ./%s (%v)\n", dest, err)
		exitWith(2)
	}
	if err := fetchWorkspace(course, stagedDir); err != nil {
		os.RemoveAll(stagedDir)
		reportWorkspaceFailure(course, err)
		exitWith(2)
	}
	if err := moveInto(stagedDir, dest); err != nil {
		os.RemoveAll(stagedDir)
		fmt.Fprintf(os.Stderr, "sboot: could not put the starter tree in ./%s (%v)\n", dest, err)
		exitWith(2)
	}

	// The four generated files BEFORE the tests are fetched (skeptic, 2026-09-03):
	// sboot.toml is what makes this directory a workspace, and a repair (P-16) is
	// keyed on it. The spec download below is the one network wait left in this
	// command, so a Ctrl-C there used to leave a full tree with no manifest —
	// exactly the "not one of ours, refusing" shape P-16 exists to end.
	if err := writeRepoFiles(dest, course, title, firstStage, specTree, true); err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}

	// The tests + grader, into the cache. Deliberately AFTER the scaffold: if this
	// half fails (offline mid-setup) the learner still has their repo and a later
	// `sboot test` will finish the job, rather than being left with nothing.
	fetchTests(course, firstStage, false)

	abs, _ := filepath.Abs(dest)
	printWorkspaceReady(abs, course, specTree)

	// Seed the progress cache: a fresh start means nothing is verified yet, and
	// writing that down is what lets `sboot test` default its stage offline
	// immediately after (currentLab needs SOME progress source).
	st := loadState()
	if st.Sync[course] == nil {
		st.setSync(course, &courseSync{Verified: map[string]string{},
			SyncedAt: time.Now().UTC().Format(time.RFC3339)})
	}
	st.recordWorkspace(course, abs, "")
	saveQuietly(st)

	// The LOCAL repo — git init, identity, first commit. Nothing here can reach
	// GitHub, and the one line localRepoStep ends on is the only thing that names it.
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "── your history starts here")
	localRepoStep(os.Stderr, abs, course, yes)

	printFirstLabIn(course, dest, firstStage, firstTitle, true)
}

// courseShape is what the files `start` writes and its last lines take from the course's
// manifest; with none, the course's id and nothing else.
func courseShape(course string, m *specManifest) (title, firstStage, firstTitle, tree string) {
	title = course
	if m == nil {
		return title, "", "", ""
	}
	if m.Title != "" {
		title = m.Title
	}
	for _, l := range m.Labs {
		if l.Live {
			firstStage, firstTitle = l.Stage, l.Title
			break
		}
	}
	return title, firstStage, firstTitle, m.Tree
}

// repairStart is `sboot start` run against a workspace that already exists: put
// back what is missing, touch nothing that is there, and say which it was.
//
// NEVER OVERWRITES A LEARNER FILE, and that is a property of the mechanism rather
// than a promise: the starter tree is unpacked to a staging directory and only the
// paths ABSENT from the workspace are copied across, so a file the learner has
// edited is not compared, not backed up, and not read. writeRepoFiles has the same
// rule for the four files it generates.
//
// `specErr` is what the request for the course's manifest failed with, if it did.
func repairStart(course, dest, firstStage string, yes bool, specErr error) {
	fmt.Printf("── %s is already here — checking what is missing\n", dest)
	var repaired []string
	checked := false                 // the starter was fetched and compared (G6666): only then can it say "nothing was missing"
	final := refusedForGood(specErr) // then the same command later gets the same answer, and is not told as a way out (G6887)

	stagedDir, err := os.MkdirTemp(filepath.Dir(absOr(dest)), ".sboot-start-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: could not create a working directory next to %s (%v)\n", absOr(dest), err)
	} else {
		defer os.RemoveAll(stagedDir)
		if err := fetchWorkspace(course, stagedDir); err != nil {
			// A repair that cannot reach the platform still repairs the cache half
			// below; say so once and carry on.
			fmt.Fprintf(os.Stderr, "sboot: could not re-fetch the starter tree (%v)\n", err)
			final = final || refusedForGood(err)
		} else {
			restored, err := copyMissing(stagedDir, dest)
			if err != nil {
				fmt.Fprintf(os.Stderr, "sboot: could not restore missing files (%v)\n", err)
			}
			checked = err == nil
			repaired = append(repaired, restored...)
		}
	}

	before, _ := cachedSpec(course)
	fetchTests(course, firstStage, final)
	if after, ok := cachedSpec(course); ok && after.dir != before.dir {
		repaired = append(repaired, "the course's tests + grading engine")
	}

	// What the course is (G6662): the platform's answer in this run, to fetchTests if not
	// before, else the course as this machine last had it. With neither, no README is written
	// and no lab is named: both would be a guess.
	m, known := fetchedManifest[course]
	if !known {
		m, known = cachedManifest(course)
	}
	title, firstStage, firstTitle, specTree := courseShape(course, &m)
	noReadme := false

	// The four generated files, restored one by one — writeRepoFiles skips what
	// exists, so this only has to notice what did not.
	for _, f := range []string{manifestName, "LICENSE", ".gitignore", "README.md"} {
		if _, err := os.Stat(filepath.Join(dest, f)); err != nil {
			if f == "README.md" && !known {
				noReadme = true
				continue
			}
			repaired = append(repaired, f)
		}
	}
	if err := writeRepoFiles(dest, course, title, firstStage, specTree, known); err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}

	// Can `sboot test` find her code (G6665)? 0.24.0 and older could leave a sboot.toml with no
	// `tree` line for a course whose folder is not os/: she is told the line, and no file of hers
	// is edited. An older workspace that does use os/ has that folder, and is not told.
	abs, _ := filepath.Abs(dest)
	named := treeFromManifest(dest)
	codeDir := filepath.Join(abs, treeOr(named))
	found := isDir(codeDir)
	tellTree := !found && named == "" && specTree != "" && isDir(filepath.Join(abs, specTree))
	switch {
	case len(repaired) == 0 && (noReadme || !found): // said below
	case len(repaired) == 0 && !checked:
		fmt.Printf("\n── could not check %s for missing files (the reason is above).\n", abs)
	case len(repaired) == 0:
		fmt.Printf("\n── nothing was missing: %s is complete.\n", abs)
	default:
		fmt.Printf("\n── repaired %s:\n", abs)
		for _, r := range repaired {
			fmt.Printf("   + %s\n", r)
		}
		fmt.Println("   your own files were not touched — only what was absent came back.")
	}
	if noReadme {
		fmt.Fprintln(os.Stderr, "sboot: README.md is missing, and was not written: sboot could not get this course's details from the platform.")
		if !final {
			fmt.Fprintln(os.Stderr, "sboot: run the same command again later to get the README back.")
		}
	}
	if tellTree {
		fmt.Fprintf(os.Stderr, "sboot: sboot.toml does not say which folder your code is in, so `sboot test` cannot find it.\n"+
			"sboot: add this line at the end of sboot.toml:\n"+
			"         tree = %q\n"+
			"sboot: if README.md says your work is in `os/`, delete README.md too, then run the same command again.\n", specTree)
	} else if !found { // the first line is the one `sboot submit` stops with
		fmt.Fprintf(os.Stderr, "sboot: no %s/ tree at %s\n", treeOr(named), codeDir)
		later := " If not, run the same command again later."
		if final {
			later = ""
		}
		fmt.Fprintln(os.Stderr, "sboot: if you renamed or moved that folder, or edited sboot.toml, change it back."+later)
	}
	origin, _ := existingRemote(abs)
	rememberWorkspace(course, abs, origin)
	localRepoStep(os.Stderr, abs, course, yes)
	if !known || !found { // no lab to name, or a `sboot test` that would stop
		return
	}
	// A repair can be over a starter nobody has touched yet (the first `start`, run
	// again): that tree is as bare as a fresh one, and gets the same block.
	printFirstLabIn(course, dest, firstStage, firstTitle, looksFresh(dest, course))
}

// printFirstLab is the handoff both paths end on: the lab to work next, the
// command that grades it, and its lesson URL (P6 — a URL at the decision moment).
//
// "Next" is the CURRENT-LAB RULE's answer, not always the first lab (D-MACOS-8,
// 2026-09-13): `sboot start` on a machine whose account had finished the course
// said "begin at lab 00 — sboot test # grades 00-welcome" while the very next bare
// `sboot test` graded lab 05 and bare `sboot` said "course complete". One rule —
// currentLab, the same one bare `test` and the dashboard read — answers here too.
// Online that is one more GET of the account's completions per `start` (bounded
// by the same 10 s the dashboard spends; courseProgress always asks the platform
// when it can, so the next command asks again — the sync is saved for the
// OFFLINE fallback, nothing more); offline the rule is not asked at all — `start`
// has seeded an empty sync, which would only ever say "the first lab". A fresh
// account resolves to the first lab exactly as before, and when the rule cannot
// answer the first lab is the honest fallback.
func printFirstLab(course, dest, firstStage, firstTitle string) {
	printFirstLabIn(course, dest, firstStage, firstTitle, false)
}

// printFirstLabIn is printFirstLab told whether `dest` holds a bare starter.
//
// A BARE STARTER UNDER AN ACCOUNT PART-WAY THROUGH (QA WK1117-1, sprint 11 #157,
// G2610). On a machine with no record of the learner's earlier workspace, `sboot
// start` for an account at lab 04 said "pick up at lab 04 — sboot test # grades
// 04-gdt-tss" over a tree holding none of labs 01–03's code; that `sboot test`
// scored 0/5 on kernel-in-rust and `sboot hint` blamed lab 04. The block now says
// what is true — a fresh starter, without those labs' code — and the two ways on:
// the learner's own copy (`sboot resume`, the remote when this machine recorded
// one), or the earlier labs again here, each by name, grades kept (a completed lab
// stays verified forever). Nothing is fetched or stored for it: the labs before
// the current one are verified by the current-lab rule's own definition, and the
// welcome lab (00) holds no code, so it is never one of them.
func printFirstLabIn(course, dest, firstStage, firstTitle string, fresh bool) {
	firstTest := firstStage
	if firstTest == "" {
		firstTest = "01-boot"
	}
	headline := firstTitle
	if headline == "" {
		headline = labSlug(firstTest)
	}
	p := painter(os.Stdout)
	current, fr := labInfo{}, (*frontierInfo)(nil)
	var st *guidanceState
	if !offline() {
		st = loadState()
		lab, f, _, err := currentLab(st, course)
		saveQuietly(st)
		if err == nil {
			current, fr = lab, f
		}
	}
	var missing []labInfo // the labs whose code a bare starter lacks
	if fresh && st != nil && (current.Stage != "" || fr != nil) {
		missing = codeLabsBefore(course, current.Stage)
	}
	if current.Stage != "" || fr != nil {
		lab := current
		if fr != nil {
			fmt.Printf("\nevery live lab in %s is already verified on this account.\n", course)
			reprove := "# re-proves any lab on this machine"
			if len(missing) > 0 {
				freshStarterLines(p, st, course, dest, missing)
				reprove = "# re-proves a lab once its code is here"
			}
			if dest != "." {
				fmt.Printf("  cd %s\n", dest)
			}
			fmt.Printf("  %s            %s\n", p(ansiGreen, "sboot test <lab>"), p(ansiDim, reprove))
			fmt.Printf("  %s                       %s\n", p(ansiGreen, "sboot"), p(ansiDim, "# the map"))
			return
		}
		if lab.Stage != firstTest {
			firstTest = lab.Stage
			headline = lab.Title
			if headline == "" {
				headline = labSlug(firstTest)
			}
		}
	}
	verb := "begin at"
	if firstStage != "" && firstTest != firstStage {
		verb = "pick up at"
	}
	// The move is the one bare `sboot` names on the same lab (QA WK2-C-1, G1450):
	// once an official grade on it PASSED and the lab is not yet Completed, that is
	// Complete on the submission's page (G972), not another `sboot test`. Only that
	// state is taken from currentNext — the one with a page to name — and only off
	// the sync the current-lab rule just filled; offline the block is unchanged.
	next, why, url := "sboot test", "# grades "+firstTest, ""
	if st != nil && current.Stage == firstTest {
		if n, w, u := currentNext(st, course, firstTest); u != "" {
			next, why, url = n, w, u
			verb = "finish"
		}
	}
	fmt.Printf("\n%s lab %s — %s:\n", verb, labNumber(firstTest), p(ansiAmber, headline))
	if len(missing) > 0 {
		freshStarterLines(p, st, course, dest, missing)
		if url == "" { // not the Complete block, which needs no code: redo by name
			// Each by name while more than one is missing: once the first passes in
			// full, a bare `sboot test` goes back to the account's current lab.
			next = "sboot test " + missing[0].Stage
			why = "# or redo " + labSpan(missing) + " here"
			if len(missing) > 1 {
				why += ", naming each lab"
			}
			why += "; your grades are kept"
		}
	}
	if dest != "." {
		fmt.Printf("  cd %s\n", dest)
	}
	fmt.Printf("  %s%s%s\n", p(ansiGreen, next), strings.Repeat(" ", max(3, 28-len(next))), p(ansiDim, why))
	if url == "" {
		url = fmt.Sprintf("%s/courses/%s/stages/%s", siteURL(), course, firstTest)
	}
	fmt.Printf("  %s\n", url)
}

// codeLabsBefore is the live labs before `stage` in the course's order that hold
// code — every one but the welcome lab — or, for stage "" (the frontier), every
// such live lab. The current-lab rule names the first live lab the account has
// not verified, so each of these is verified. Reads only the lab list this
// command already fetched or cached.
func codeLabsBefore(course, stage string) []labInfo {
	labs, _ := cachedLabsInfo(course)
	var out []labInfo
	for _, l := range labs {
		if stage != "" && l.Stage == stage {
			break
		}
		if l.Live && !isWelcomeLab(l.Stage) {
			out = append(out, l)
		}
	}
	return out
}

// labSpan names a run of labs the way the CLI says them: "lab 01", "labs 01–03".
func labSpan(labs []labInfo) string {
	first, last := labNumber(labs[0].Stage), labNumber(labs[len(labs)-1].Stage)
	if len(labs) == 1 {
		return "lab " + first
	}
	return "labs " + first + "–" + last
}

// freshStarterLines are the lines a bare starter gets under an account with
// verified code labs (G2610): what is missing, and the way back to the learner's
// own code as commands that work from where they are printed (ownCodeLines) —
// the remote this machine recorded, else the placeholder resume.go's notes use.
func freshStarterLines(p func(string, string) string, st *guidanceState, course, dest string, missing []labInfo) {
	fmt.Printf("  this folder is a fresh starter, without %s's code (verified on your account).\n", labSpan(missing))
	url, why := repoURLPlaceholder, "  your own code instead, if you pushed it with `sboot repo`:"
	if rec := st.Workspaces[course]; rec != nil && rec.Remote != "" {
		url, why = rec.Remote, "  your own code instead:"
	}
	fmt.Println(p(ansiDim, why))
	if url == repoURLPlaceholder {
		fmt.Println(p(ansiDim, "  "+repoURLNote))
	}
	for _, c := range ownCodeLines(url, course, besideStarter(dest)) {
		printCommands(os.Stdout, "    ", p(ansiGreen, c))
	}
}

// refusedForGood: the platform answered, and its answer to the same request later is the same: a 4xx, but not
// a 429. No answer, and a 5xx, are not.
func refusedForGood(err error) bool {
	var e *apiError
	return errors.As(err, &e) && platformAnswerCode(e.status) != exitPlatform
}

// fetchWorkspace downloads the course's starter tree into `dest`.
func fetchWorkspace(course, dest string) error {
	req, err := authedRequest("GET", apiURL()+"/api/v1/courses/"+course+"/workspace", nil)
	if err != nil {
		return err
	}
	resp, err := send(&http.Client{Timeout: 120 * time.Second}, req)
	if err != nil {
		return fmt.Errorf("could not reach the platform (%w)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Err string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		if e.Err == "" {
			e.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &apiError{status: resp.StatusCode, msg: e.Err}
	}
	return extractTarGz(resp.Body, dest)
}

func reportWorkspaceFailure(course string, err error) {
	e, ok := err.(*apiError)
	lead := ""
	if ok && e.status >= 500 {
		lead = "the platform had a problem on its side: "
	}
	fmt.Fprintf(os.Stderr, "sboot: %s%v\n", lead, err)
	if ok {
		if e.status == http.StatusUnauthorized {
			reportSignedOut("sboot start " + course)
			return
		}
		// The platform ANSWERED — a renamed course (410, naming the new id), a
		// course it does not have, a lab this account cannot open. Nothing is
		// "coming back"; the message above already says what to do instead.
		if e.status >= 400 && e.status < 500 {
			fmt.Fprintln(os.Stderr, "sboot: nothing was left on disk.")
			return
		}
	}
	fmt.Fprintln(os.Stderr, "sboot: nothing was left on disk. Run the same command again; if it still fails, wait a few minutes.")
}

// reportSignedOut answers a 401 on the first command anyone runs.
//
// `sboot login` FIRST, the token second (P-6, 2026-09-02). A bare "invalid or
// missing token" is a dead end — the reader has no idea a token exists — and the
// old answer sent them to a web page to copy one into an env var, which is the
// fallback, not the path the lesson teaches. `sboot login` connects the machine
// in one command with a browser approval and stores the credential; the export
// stays for CI and for anyone whose browser cannot be reached.
//
// `retry` is the command the reader was running, printed verbatim as the second
// step — `sboot start <course>` or `sboot resume <what they typed>` — because the
// point of naming it is that they can paste it.
//
// With SBOOT_TOKEN set the 401 is about that token, and `sboot login` would pair nothing (G6993).
func reportSignedOut(retry string) {
	if refusedVariable() {
		fmt.Fprintf(os.Stderr, "\n  P%s\n  Then run this again:\n    %s\n", freshTokenWay()[1:], retry)
		return
	}
	p := painter(os.Stderr)
	fmt.Fprintf(os.Stderr, "\n  This machine is not connected to your account yet:\n")
	fmt.Fprintf(os.Stderr, "    %s\n", p(ansiGreen, "sboot login"))
	fmt.Fprintf(os.Stderr, "    %s\n", retry)
	fmt.Fprintf(os.Stderr, "\n  No browser here? Take a token from %s/account instead:\n", siteURL())
	fmt.Fprintf(os.Stderr, "    %s\n", tokenSetLine("<the token>"))
}

// fetchTests puts the course's tests and grading engine in the cache, and the
// first live lab's checks beside them. Never fatal: the workspace is on disk and
// the next `sboot test` finishes the job. Unless the platform has `refused` this course: then the
// next one is refused too, and the reason is all there is to say (G6887). The caller knows that;
// ensureSpec's error is plain text and does not. It reports whether the course's tests can be used here.
func fetchTests(course, firstStage string, refused bool) bool {
	s, err := ensureSpec(course, "")
	if err != nil {
		if refused {
			fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
			return false
		}
		fmt.Fprintf(os.Stderr, "sboot: note — the tests are not cached yet (%v)\n", err)
		fmt.Fprintln(os.Stderr, "sboot: once that is solved, `sboot test` downloads them.")
		return false
	}
	// Only the FIRST lab's tests. Per-lab download is the point: tests for labs
	// this learner has not reached never touch their disk
	// (the workspace-split design "Per-lab test download, not per-course").
	if firstStage != "" {
		if err := fetchLab(s, firstStage); err != nil {
			debugf("first lab not fetched at start: %v", err)
		}
	}
	return true
}

// ── the small filesystem half of start ──────────────────────────────────────────

func absOr(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func dirNonEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

// moveInto puts a staged tree at `dest`, which is either absent or an empty
// directory somebody made in advance.
func moveInto(staged, dest string) error {
	if st, err := os.Stat(dest); err == nil && st.IsDir() {
		// An empty directory the learner created for us: replace it, so the rename
		// below works the same way on every OS (Windows refuses to rename onto an
		// existing directory even when it is empty).
		if err := os.Remove(dest); err != nil {
			// Not removable — fall back to copying the contents across.
			_, cerr := copyMissing(staged, dest)
			if cerr != nil {
				return cerr
			}
			return os.RemoveAll(staged)
		}
	}
	if err := os.Rename(staged, dest); err == nil {
		return nil
	}
	// Different filesystems (a TMPDIR override, a mounted home): copy instead.
	if _, err := copyMissing(staged, dest); err != nil {
		return err
	}
	return os.RemoveAll(staged)
}

// copyMissing copies every file under `src` to `dst` that is NOT already there,
// and returns the workspace-relative names of the ones it wrote.
//
// The never-overwrite rule is the whole function: an existing path is skipped
// before it is opened, so a file the learner has edited is not read, not compared
// and not replaced.
func copyMissing(src, dst string) ([]string, error) {
	var written []string
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, p)
		if relErr != nil || rel == "." {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if _, err := os.Stat(target); err == nil {
			return nil // theirs — leave it alone
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info, err := d.Info(); err == nil {
			mode = info.Mode().Perm()
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, b, mode); err != nil {
			return err
		}
		written = append(written, filepath.ToSlash(rel))
		return nil
	})
	return written, err
}

// reportTooLarge explains an HTTP 413 (G5587): the platform's sentence when it sent
// one, ours when the body is anything else (the host's edge refuses a large body
// before our route runs, with a page of its own, which is never printed), then the
// sizes, the largest files that were packed, and what to do. The limit is the
// platform's to know: no number of it is in this binary, which cannot be recalled.
func reportTooLarge(r repo, stage, platformSays string, packed, capture int) {
	mb := func(n int64) string {
		if n < 1e5 {
			return "under 0.1 MB"
		}
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	tree := r.treeName()
	if said := serverMessage(platformSays); said != "" {
		fmt.Fprintf(os.Stderr, "sboot: submission rejected: %s (HTTP 413)\n", said)
	} else {
		fmt.Fprintln(os.Stderr, "sboot: this submission is too large for the platform to accept, so it was not graded (HTTP 413).")
	}
	fmt.Fprintf(os.Stderr, "sboot: %s/ is %s once packed for upload; the record of your run, which holds what it printed, is %s.\n", tree, mb(int64(packed)), mb(int64(capture)))

	type file struct {
		name string
		size int64
	}
	var files []file
	root := treeRoot(r.osDir())
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // it packed a moment ago; a name lost here costs a hint
		}
		if d.IsDir() && p != root && neverPacked(d.Name()) {
			return filepath.SkipDir
		}
		if info, err := d.Info(); err == nil && d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, file{tree + "/" + filepath.ToSlash(rel), info.Size()})
		}
		return nil
	})
	slices.SortFunc(files, func(a, b file) int { return cmp.Compare(b.size, a.size) })
	fmt.Fprintf(os.Stderr, "sboot: the largest files in %s/, before packing:\n", tree)
	for _, f := range files[:min(3, len(files))] {
		fmt.Fprintf(os.Stderr, "         %s  (%s)\n", serverMessage(f.name), mb(f.size))
	}
	fmt.Fprintf(os.Stderr, "sboot: move what your code does not need out of %s/, then run `sboot submit %s` again.\n", tree, stage)
	fmt.Fprintln(os.Stderr, "sboot: if it is the record of your run that is big, make your code print less, then submit again.")
}

// isSource: a file the build reads as her code, by its name. Not Cargo.lock, which cargo writes, nor
// ._main.rs, which macOS keeps beside main.rs on a disk that is not its own.
func isSource(name string) bool {
	if strings.HasPrefix(name, "._") {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".c", ".h", ".s", ".rs", ".toml", ".ld", ".asm", ".mk":
		return true
	}
	return name == "Makefile" || name == "rust-toolchain"
}

// isBuildOutput is a folder where no source of hers is looked for: what is never packed, and the
// C courses' and an older course's output.
func isBuildOutput(dir string) bool { return neverPacked(dir) || dir == "out" || dir == "build" }

// sourceSums is every source file of hers now, by its name in the archive. One that cannot be read
// is left out; the packing stops at it.
func sourceSums(dir string) map[string][sha256.Size]byte {
	root, sums := treeRoot(dir), map[string][sha256.Size]byte{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		switch {
		case err != nil || p == root:
		case d.IsDir() && isBuildOutput(d.Name()):
			return filepath.SkipDir
		case d.Type().IsRegular() && isSource(d.Name()):
			if data, err := os.ReadFile(p); err == nil {
				rel, _ := filepath.Rel(root, p)
				sums[filepath.ToSlash(rel)] = sha256.Sum256(data)
			}
		}
		return nil
	})
	return sums
}

// changedSince is the first source file, by name, whose packed bytes are not the ones it had
// before, or that is gone. Known: an edit made and undone while sboot runs, a new file, and a
// file with no source file's name (data that the code includes) are not seen.
func changedSince(before, packed map[string][sha256.Size]byte) string {
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if now, there := packed[name]; !there || now != before[name] {
			return name
		}
	}
	return ""
}

// unsent is a thing below her source folder that the packing leaves out, because it is no plain file.
type unsent struct {
	name   string // from her source folder, with "/"
	link   bool
	folder bool // it leads to a folder
	dead   bool // it leads nowhere she can reach, so what it stood for is not known
}

// mayHang: a pipe or socket with a source file's name, outside build output. A build that takes *.c
// opens a pipe and waits for a writer. Nothing unsent stops a submit (B310, B314): sboot cannot tell
// what the build reads from what it does not, and says so instead.
func (u unsent) mayHang() bool {
	return !u.link && !u.folder && isSource(path.Base(u.name)) && !slices.ContainsFunc(strings.Split(u.name, "/"), isBuildOutput)
}

// notPlain is everything in her source that is unsent, but for an editor's lock: Emacs keeps a link
// to nothing, .#noalloc.c, beside a file with unsaved changes.
func notPlain(dir string) (left []unsent) {
	root := treeRoot(dir)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == root {
			return nil // what cannot be read stops the packing, which says so
		}
		if d.IsDir() {
			if neverPacked(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() || neverPacked(d.Name()) || strings.HasPrefix(d.Name(), ".#") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		_, notALink := os.Readlink(p)
		at, err := os.Stat(p)
		left = append(left, unsent{name: filepath.ToSlash(rel), link: notALink == nil, folder: err == nil && at.IsDir(), dead: err != nil})
		return nil
	})
	return left
}

// byKind is the links with a source file's name, those to a folder, the other links, and the rest.
func byKind(left []unsent) (source, folders, links, rest []unsent) {
	for _, u := range left {
		switch {
		case u.folder:
			folders = append(folders, u)
		case !u.link:
			rest = append(rest, u)
		case isSource(path.Base(u.name)):
			source = append(source, u)
		default:
			links = append(links, u)
		}
	}
	return source, folders, links, rest
}

// unsentShown is how many names one list holds; the others are counted.
const unsentShown = 3

// unsentNames is "metal/a.c, metal/b.c and metal/c.c", or "…, metal/c.c and 2 more". Never where a
// link leads: that may be private.
func unsentNames(tree string, us []unsent) string {
	var names []string
	for _, u := range us[:min(len(us), unsentShown)] {
		names = append(names, tree+"/"+serverMessage(u.name))
	}
	if more := len(us) - len(names); more > 0 {
		names = append(names, fmt.Sprintf("%d more", more))
	}
	if last := len(names) - 1; last > 0 {
		return strings.Join(names[:last], ", ") + " and " + names[last]
	}
	return names[0]
}

// unsentNotes is what she is told before anything is sent: a line for the links that are likely her
// code, one for all other links, one for what is no link.
func unsentNotes(tree string, left []unsent) (lines []string) {
	source, folders, links, rest := byKind(left)
	switch len(source) {
	case 0:
	case 1:
		lines = append(lines, unsentNames(tree, source)+" is a link, so it is not sent: sboot sends files, never links. If your code uses it, replace the link with the file itself and submit again.")
	default:
		lines = append(lines, unsentNames(tree, source)+" are links, so they are not sent: sboot sends files, never links. If your code uses one, replace that link with the file itself and submit again.")
	}
	var also []string
	list := func(us []unsent, one, many string) {
		switch len(us) {
		case 0:
		case 1:
			also = append(also, fmt.Sprintf("1 %s (%s)", one, unsentNames(tree, us)))
		default:
			also = append(also, fmt.Sprintf("%d %s (%s)", len(us), many, unsentNames(tree, us)))
		}
	}
	list(folders, "link to a folder", "links to folders")
	if len(source)+len(folders) > 0 {
		list(links, "other link", "other links")
	} else {
		list(links, "link", "links")
	}
	if len(also) > 0 {
		uses, link := "one", "that link"
		if len(folders)+len(links) == 1 {
			uses, link = "it", "the link"
		}
		itself := "file or folder"
		switch {
		case len(links) == 0:
			itself = "folder"
		case len(folders) == 0 && !slices.ContainsFunc(links, func(u unsent) bool { return u.dead }):
			itself = "file"
		}
		lines = append(lines, "not sent: "+strings.Join(also, " and ")+". That is fine unless your code uses "+uses+"; if it does, replace "+link+" with the "+itself+" itself.")
	}
	switch len(rest) {
	case 0:
	case 1:
		lines = append(lines, unsentNames(tree, rest)+" is not a plain file, so it is not sent.")
	default:
		lines = append(lines, unsentNames(tree, rest)+" are not plain files, so they are not sent.")
	}
	return lines
}

// unsentWhy is the line beside an official score below full marks, "" when no link was left out.
func unsentWhy(tree string, left []unsent) string {
	source, folders, links, _ := byKind(left)
	switch all := slices.Concat(source, folders, links); len(all) {
	case 0:
		return ""
	case 1:
		return unsentNames(tree, all) + " is a link and was not sent; that may be why the score is not full."
	default:
		return unsentNames(tree, all) + " are links and were not sent; that may be why the score is not full."
	}
}

// leftOutNote is what `sboot test` says below full marks when what is tested is a copy of her folder and a
// link in her folder is not in it; "" otherwise. The copy is `run`'s (cache.go copyOSTree; G7191), or the
// one the engine builds a trail lab from, on every computer (G7991). That one is made after sboot's own
// build, which reads her folder through the linked `os`: when it failed there was no copy, and there is no
// note. A refusal by the engine keeps it, though one made at resolve comes before the copy too. sboot does not know whether
// her code uses the link: hence "if". Not seen: a link below src/target/, which the copy enters and
// notPlain does not (G7990).
func leftOutNote(r repo, run, stage string, buildFailed bool) string {
	if st, err := os.Lstat(filepath.Join(run, stagedTree)); (err != nil || !st.IsDir()) && (buildFailed || !trailLab(run, stage)) {
		return "" // a link to her folder, a junction too: nothing was left out
	}
	source, folders, links, _ := byKind(notPlain(r.osDir()))
	left := slices.DeleteFunc(slices.Concat(source, folders, links), func(u unsent) bool { return !u.link })
	if len(left) == 0 {
		return ""
	}
	itself := "file or folder"
	switch {
	case slices.ContainsFunc(left, func(u unsent) bool { return u.dead }):
	case !slices.ContainsFunc(left, func(u unsent) bool { return u.folder }):
		itself = "file"
	case !slices.ContainsFunc(left, func(u unsent) bool { return !u.folder }):
		itself = "folder"
	}
	are, uses := " are links", "one"
	if len(left) == 1 {
		are, uses = " is a link", "it"
	}
	return unsentNames(r.treeName(), left) + are + ". Here sboot tests a copy of your folder, without links. If your code uses " +
		uses + ", that is our limit, not your fault: put the " + itself + " itself there and test again."
}

// neverPacked is a folder a submission leaves out: build output, and git's own.
func neverPacked(dir string) bool { return dir == "target" || dir == ".git" }

// treeRoot is the folder a source folder really is: the learner may keep it elsewhere and leave a
// link in its place, and a walk does not enter a link it is handed (G7211). filepath.EvalSymlinks
// goes through a symbolic link and stops at a Windows junction, which os.Readlink reads.
func treeRoot(dir string) string {
	if to, err := filepath.EvalSymlinks(dir); err == nil {
		dir = to
	}
	if st, err := os.Lstat(dir); err == nil && isLink(st.Mode()) {
		if to, err := os.Readlink(dir); err == nil {
			if !filepath.IsAbs(to) {
				to = filepath.Join(filepath.Dir(dir), to)
			}
			return to
		}
	}
	return dir
}

// tooWide: her source folder is a link that leads to her home folder, to the folder her project
// is in, or above either. Packing that would send private files.
func tooWide(r repo) bool {
	st, err := os.Lstat(r.osDir())
	if err != nil || !isLink(st.Mode()) {
		return false
	}
	root := treeRoot(r.osDir())
	home, err := os.UserHomeDir()
	return within(r.dir, root) || err == nil && within(home, root)
}

// tarGzDir packages a directory (source only: build artifacts excluded).
func tarGzDir(dir string) ([]byte, error) { return tarGzDirSep(dir, filepath.Separator) }

// tarGzDirSep is tarGzDir with the host's path separator injected, which is what makes
// the "/"-separated entry-name rule below provable on a host whose separator is already
// "/" — i.e. on every machine this is developed and per-PR-tested on. Nothing but a test
// passes anything other than filepath.Separator.
func tarGzDirSep(dir string, sep rune) ([]byte, error) {
	archive, _, err := packTree(dir, sep)
	return archive, err
}

// packTree is the archive, and the sha256 of each file in it by its name there.
func packTree(dir string, sep rune) (archive []byte, packed map[string][sha256.Size]byte, err error) {
	dir = treeRoot(dir)
	packed = map[string][sha256.Size]byte{}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		// Tar entry names are "/"-separated BY SPEC, and the server's extractor reads
		// them that way (grader.ExtractSourceTar). A Windows walk hands us
		// `kernel\main.rs`, which the extractor takes
		// for a FILENAME, not a path: the learner's whole tree would land on the server
		// as flat files with backslashes in their names, and grading would score an
		// empty kernel (L11 — confirmed on a windows-latest runner 2026-07-27).
		name := rel
		if sep != '/' {
			name = strings.ReplaceAll(name, string(sep), "/")
		}
		if d.IsDir() {
			if neverPacked(d.Name()) {
				return filepath.SkipDir
			}
			return tw.WriteHeader(&tar.Header{
				Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755,
			})
		}
		if !d.Type().IsRegular() {
			return nil // skip symlinks etc.; the server rejects them anyway
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data)),
		}); err != nil {
			return err
		}
		packed[name] = sha256.Sum256(data)
		_, err = tw.Write(data)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), packed, nil
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n"+prefix)
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// printWorkspaceReady is `sboot start`'s closing paragraph. The tree name and what
// it holds both come from the course (dogfood F00-1): `rust-for-systems` unpacks a
// `db/` holding a SQLite reader, and was told `os/ is yours` and that publishing it
// publishes a kernel it does not have. It says what the repo holds, never where
// the course's tests live (ledger G635, RFB-A-7: pages say what, not how).
func printWorkspaceReady(abs, course, specTree string) {
	fmt.Printf("\n── your workspace is ready: %s\n", abs)
	fmt.Printf("   %s/ is yours. sboot.toml says which course this is.\n", treeOr(specTree))
	fmt.Printf("   Publishing this repo publishes %s and the starter code it grew from.\n", treeSubject(course))
}
