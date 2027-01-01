// sboot hint — the pull-based failure-guidance ladder
// (the failure-guidance spec "Failure guidance v2", ratified 2026-08-08).
//
// v1 PUSHED help: it counted consecutive failures and auto-escalated to Layer 2
// on the third strike. v2 PULLS: the learner asks, and each ask climbs one rung.
// Asking is itself the genuine-effort gate, so the strike machinery is not
// needed here — what remains is one monotonic per-check marker ("highest rung
// revealed"), which doubles as the `[hint N of M]` display. The live os-rust
// course keeps its v1 mechanism untouched; this verb is the v2 surface every
// new course (kernel-in-rust first) uses.
//
//	sboot hint <stage>              the first currently-failing check's next rung
//	sboot hint <stage> <check-id>   a specific check's next rung
//
// WHERE THE PIECES LIVE. The authored text ships as `hints.json` at the spec
// root (staged into the run dir by stageRun, like everything else in the spec
// bundle); the failing set is what the last local grade recorded in state.json
// (state.go LastFailed — "test writes, hint reads"); the rung marker is
// state.json's hint_rungs. Offline-first: the hint itself needs no server. Since
// 2026-09-13 each hint SHOWN sends one content-free usage event afterwards
// (telemetry.go — course, lab, check, depth, kind; skipped under SBOOT_OFFLINE,
// and a failure is swallowed), and a build failure has a ladder of its own
// (buildhint.go).
//
// Ported from content/courses/kernel-in-rust/proto/hint.py, with three deliberate
// divergences: (1) the failing set comes from the recorded verdict rather than
// a KTAP transcript — the CLI already has the engine's per-check results, so
// re-parsing serial output would be a second opinion about what failed; (2) the
// ladder's last rung and its past-the-ladder copy hand off to the NEXT RUNG —
// `sboot explain`, then `sboot reveal` — and to the same chat on the lab page's
// `#stuck` anchor. (This copy named only the web surface between 2026-08-13 and
// 2026-08-23, while the terminal verbs were unbuilt: "a hint must never name a
// command that doesn't exist". They exist now — explain.go, reveal.go — so the
// spec's own hand-off wording is restored; the web surface stays named beside
// them, because the chat there keeps context across turns.); (3) the prototype's
// `--observed` evidence line is not a FLAG — it is wired (2026-08-23), and the
// CLI supplies it rather than the learner. `sboot test` records each failing
// check's Layer 0 into state.json, and the deepest authored rung matches its
// `evidence` selectors against that to name the cause THIS run points at
// (the failure-guidance spec "EVIDENCE-SELECTED"). A rung with no selectors, and
// a selector that matches nothing, render exactly as they did before.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const hintsFileName = "hints.json"

// hintEntry is one check's authored rungs: L1 always, L2 when the check
// warranted a full debug ladder. A check with no l2 shows `[hint 1 of 1]` and
// hands straight off to the lab page's #stuck anchor.
type hintEntry struct {
	L1 string `json:"l1"`
	L2 string `json:"l2"`
	// The EVIDENCE-SELECTED last line, optional and per check
	// (the failure-guidance spec: "the last line names the cause the learner's own
	// capture points at"). Rules are tried in order and the FIRST match wins, so
	// they are authored specific-before-general. A check with none — every check
	// in every course until 2026-08-23 — renders exactly as it always did.
	Evidence []evidenceRule `json:"evidence,omitempty"`
}

// evidenceRule is one authored selector: a pattern to look for in what the
// learner's own run did, and the line to add when it is there.
//
// The pattern side deliberately matches only the LEARNER'S evidence, never their
// source or the rubric — the whole point is to say which of the ladder's causes
// this run points at, and the ladder is already written.
type evidenceRule struct {
	// Substring, case-insensitive. Case folding is not a nicety: the strings
	// worth keying on are compiler and libtest output ("attempt to subtract with
	// overflow", "range end index"), and an author who capitalises one has
	// written a rule that silently never fires.
	Match string `json:"match,omitempty"`
	// Any-of, for one cause with several spellings ("index out of bounds" and
	// "range end index" are the same bug reported by two different panics).
	MatchAny []string `json:"match_any,omitempty"`
	// The authored line, appended to the deepest rung. Prose, like every other
	// string in this file, and under the same rule: name the cause, never the fix.
	Then string `json:"then"`
}

// selectEvidence picks the authored line this run's evidence points at, or ""
// when nothing matches.
//
// "" IS THE DESIGNED OUTCOME, not a failure: a selector that matches nothing
// falls back to the static rung, which is the whole ladder and is already
// complete on its own. So a rule may be added for a cause that is merely likely,
// and an author is never tempted to write a catch-all that would guess.
func selectEvidence(rules []evidenceRule, observed string) string {
	if observed == "" {
		return ""
	}
	hay := strings.ToLower(observed)
	for _, r := range rules {
		if r.Then == "" {
			continue
		}
		if r.Match != "" && strings.Contains(hay, strings.ToLower(r.Match)) {
			return r.Then
		}
		for _, m := range r.MatchAny {
			if m != "" && strings.Contains(hay, strings.ToLower(m)) {
				return r.Then
			}
		}
	}
	return ""
}

// hintsFile is hints.json: authored, shipped with the spec, never generated.
// `_comment` and any future keys are ignored by construction.
type hintsFile struct {
	Checks map[string]hintEntry `json:"checks"`
	// Per-LAB ladders, keyed by the full stage id (2026-10-19, sprint 3 #34; the
	// TPM's Q1 ruling (a)): `build` is the lab's BUILD ladder, the one a compile
	// error is answered from (buildhint.go — selected by the stage's name, never by
	// a guess over a check's text), and `stub` the stub-state ladder a check gets
	// while its run stops at a `todo!()` (stubhint.go). A binary older than this
	// reads only `checks`, and so does the lab page (data.ts), so a course can author
	// these before the CLI that serves them ships. The tutor is the one reader that
	// sees them: platform/ai/bundle.ts buildExplainRequest puts this lab's own hints
	// into its prompt, its `labs` entry included, so that text reaches the AI (harmless:
	// it is free-tier text the tutor already sits above).
	Labs map[string]labHints `json:"labs,omitempty"`
	// The labs `sboot reveal` has nothing for (stage ids): no ladder offers it there
	// (G5042). In the file because the hint works offline; G5043 holds the list to the
	// server's own answer. A spec from before the key offers reveal on every lab.
	NoReveal []string `json:"no_reveal,omitempty"`
}

// readHints is what a course publishes for one lab: the course's file, and over it the lab's own,
// labs/<stage>/hints.json, which comes with the lab's tests (P174; G5346). No course ships that one
// yet; an entry in both is the lab's. `found` when either is there.
func readHints(root, stage string) (hf hintsFile, found bool, _ error) {
	hf.Checks, hf.Labs = map[string]hintEntry{}, map[string]labHints{}
	for _, file := range []string{hintsFileName, filepath.Join("labs", stage, hintsFileName)} {
		b, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			continue
		}
		var one hintsFile
		if err := json.Unmarshal(b, &one); err != nil {
			return hf, true, err
		}
		found = true
		maps.Copy(hf.Checks, one.Checks)
		maps.Copy(hf.Labs, one.Labs)
		hf.NoReveal = append(hf.NoReveal, one.NoReveal...)
	}
	return hf, found, nil
}

// labHints is one lab's entry under hints.json `labs`.
type labHints struct {
	Build *hintEntry `json:"build,omitempty"`
	Stub  *stubEntry `json:"stub,omitempty"`
}

// prepareHint is prepare for a hint, which grades nothing: beside a session the learner ends
// herself (`sboot debug`) it reads what that one staged, and otherwise it holds the project as a
// run does, since staging under a run spoils it (runlock.go).
func prepareHint(r repo, stage string) string {
	run, err := workDir(r.course, r.dir)
	if err == nil {
		projectHeld, err = lockRun(run, "hint", func() { fmt.Fprintln(os.Stderr, waitingLine) })
	}
	if err == nil {
		awaitRemoval(run)
	}
	var session *errSession
	if errors.As(err, &session) {
		return run
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sboot: %v\n", err)
		exitWith(2)
	}
	return prepare(r, stage, "hint")
}

// runHint prints the next rung for one failing check. Exit codes: 0 for a hint
// (or an honest "nothing to hint"), 1 for a check with no authored hint, 2 for
// "run sboot test first" and setup problems.
//
// `stageDefaulted` says the stage came from the current-lab rule rather than the
// learner — the header then names both the stage and the chosen check, which is
// how the defaults stay visible (§11.c) and how the learner discovers they can
// target other checks.
func runHint(r repo, stage, checkID string, stageDefaulted bool) int {
	// Same prepare path as `sboot test`: the spec (and with it hints.json) is
	// fetched and staged, offline falling back to the cache.
	run := prepareHint(r, stage)
	defer releaseProject()

	st := loadState()

	// A run that produced no verdict at all is the freshest thing we know —
	// noteRunError clears it the moment anything grades — and it is the case
	// `sboot test` sends here with "stuck? sboot hint" only for hint to answer
	// "run sboot test first" (dogfood F00-4/5). Answer the run they actually had.
	//
	// BEFORE hints.json is looked for (2026-09-02, G141). This answer is code, not
	// an authored hint, and it needs no file: a course that publishes no hints
	// meets a missing linker on a fresh machine exactly like one that does, and
	// "no hints published" is the wrong thing to say to someone whose build just
	// died in the operating system's own output.
	if checkID == "" {
		if reason := st.lastRunError(r.course, stage); reason != "" {
			buildOut := st.buildOut(r.course, stage)
			url := stageStuckURL(r.course, stage)
			// A build that stopped at a failed download (sprint 23 #348) has no error of
			// the learner's to climb a ladder over, whatever else its output holds.
			if st.downloadFailed(r.course, stage) {
				reason = runErrorDownload
			}
			// The engine asks cargo what the project builds before anything else, and refuses
			// the lab when there is none (G6482). Asked of this machine now, never read from
			// the engine's words, and only for a project that is cargo's.
			if reason == "engine" && fileExists(filepath.Join(r.dir, r.treeName(), "Cargo.toml")) {
				if _, err := exec.LookPath("cargo"); err != nil {
					reason = "toolchain:cargo"
				}
			}
			// Only a lab whose project the engine reads whole refuses a Cargo.toml that cargo
			// never opens; elsewhere "move that project out" would be wrong advice (B330).
			if reason == "engine" && !courseOwnedRun(run, stage) {
				buildOut = ""
			}
			// A C course's build that found no clang or no ld.lld is a missing tool (G7225).
			if reason == "build" && !cargoCourse(r.course) {
				if tools := missingCTools(hostOS, buildOut); len(tools) > 0 {
					reason = "toolchain:" + strings.Join(tools, "+")
				} else if failedClang(buildOut) != "" {
					reason = runErrorClangFailed
				}
			}
			// A compile error has a ladder of its own (buildhint.go, 2026-09-13).
			// The missing-linker case keeps its branch in renderBlockedHint, FIRST
			// and unchanged: that first error is the operating system's, not code.
			if reason == "build" && !missingLinker(hostOS, buildOut) {
				if text, shown, ok := runBuildHint(r, stage, run, st, buildOut, url); ok {
					if err := st.save(); err != nil {
						debugf("could not save hint state: %v", err)
					}
					fmt.Println(text)
					reportHintShown(r.course, stage, shown)
					return 0
				}
			}
			fmt.Println(renderBlockedHint(r, stage, reason, buildOut, url))
			reportHintShown(r.course, stage, blockedHintShown(reason, buildOut))
			return 0
		}
	}

	// A run that COUNTED NOTHING although the kernel printed something (B115, G4313):
	// the bare ask answers with the engine's own sentence for the run, which `sboot
	// test` just printed, and opens and spends no hint — the run says nothing about any
	// row. Code, not an authored hint, so before hints.json is looked for (as G141's
	// answer above). It sends no usage event: the platform's list of kinds has none for
	// an answer that shows no hint, and /api/v1 is append-only. A named ask goes on
	// below and climbs the row's ladder under the same header.
	cn := st.countedNothingRun(r.course, stage)
	if cn != nil && checkID == "" {
		fmt.Fprintln(os.Stderr, countedNothingHeader(stage, ""))
		fmt.Fprintln(os.Stderr)
		fmt.Println(renderCountedNothing(stage, cn, countedNothingLog(run, cn), stageStuckURL(r.course, stage)))
		return 0
	}

	hf, found, err := readHints(run, stage)
	if !found && err == nil {
		// Not an error: a course simply may not publish hints (os-rust's v1
		// guidance lives in lab.toml instead). Exit 0 — nothing is wrong.
		fmt.Printf("no hints published for %s.\n", r.course)
		return 0
	}
	if err != nil {
		// A hints.json we shipped that does not parse is OUR bug, same posture as
		// an unreadable rubric in resolve.
		fmt.Fprintf(os.Stderr, "sboot: the hints for %s are unreadable (%v) — "+freshCopy+". "+
			"Report it if it persists.\n", r.course, err)
		return 2
	}
	if len(hf.Checks) == 0 && len(hf.Labs) == 0 {
		fmt.Printf("no hints published for %s.\n", r.course)
		return 0
	}

	failing, graded := st.lastFailed(r.course, stage)

	target := checkID
	checkDefaulted, noTranscript := false, false
	if target == "" {
		if !graded {
			fmt.Fprintf(os.Stderr, "Run `sboot test %s` first, then `sboot hint` picks up what failed "+
				"— or name a check: `sboot hint %s <check-id>`.\n", stage, stage)
			return 2
		}
		if len(failing) == 0 {
			// Said of the recorded run and no more: the server may have failed the lab since,
			// and its verdict is not kept here (G7387).
			fmt.Printf("✓ nothing to hint on %s:\n"+
				"  every check passed in the last run recorded on this machine.\n"+
				"  If your official grade failed, what `sboot submit` printed says why.\n"+
				"  The lab page marks the checks that failed in your latest run, under Grading:\n"+
				"  %s\n", stage, labPageURL(r.course, stage))
			return 0
		}
		// Bare `sboot hint` targets one failing check and prints its id (in the
		// header below), which is how the learner discovers they can target others.
		target = defaultHintTarget(failing)
		checkDefaulted = true
		// A run with nothing on the wire answers with the course's no-output entry,
		// not the first row it failed (G2538): see noCheckTarget.
		if amb := noCheckTarget(st, &hf, r.course, stage, failing); amb != "" {
			target, noTranscript = amb, true
		}
	} else if graded && len(failing) > 0 && target == ambientNoOutput(hf, failing) {
		// The no-output entry is no row of the lab, so it is never "passing": named
		// (the page's grading table and kernel-in-rust's starter name it), it is
		// served while anything fails, at whatever rung the learner has reached.
	} else if graded && !containsString(failing, target) {
		// A passing check cannot be the thing to hint — and refusing here is what
		// lets the rung marker stay monotonic-forever without ever gating a
		// passing learner (failure-guidance.md v2). If the stage has never been
		// graded we take the learner's word that it is failing, as the prototype
		// does. No ✓: all that is known is that the id is not among the failed ones,
		// which holds for a mistyped id too (G7387).
		fmt.Printf("nothing to hint on %s:\n"+
			"  it did not fail in the last run recorded on this machine.\n"+
			"  `sboot hint %s` picks a check that did, if there is one.\n"+
			"  If your official grade failed, what `sboot submit` printed says why.\n", target, stage)
		return 0
	}

	// The stub state (stubhint.go, G1171): the target's own recorded run stopped at
	// a `todo!()` in the learner's code, and this lab authors a stub ladder. It is
	// chosen from the learner's evidence and answered with authored text; the
	// check's own ladder is left where it was. When the learner's own source says the
	// `todo!()` is in a function of theirs rather than a body the lab ships
	// (stubPanic.owner, G2497), the check's own ladder answers instead, under the
	// harness's one sentence naming their file:line.
	//
	// NEVER while the stage's last run stopped at the build (requirement 2): a build
	// that failed ran no test, so the evidence on record belongs to an older run,
	// and a named `sboot hint <stage> <check>` still reaches here then.
	stubbed, isStub := stubPanic{}, false
	ownNote := ""
	stub := hf.labStub(stage)
	if stub != nil && st.lastRunError(r.course, stage) == "" {
		stubbed, isStub = classifyStub(st.evidence(r.course, stage, target))
		if isStub && stubbed.owner(r.osDir()) == stubOwnerLearner {
			ownNote, isStub = ownStubNote(stage, stubbed.where(run, r.tree)), false
		}
	}

	entry, ok := hf.Checks[target]
	if !ok && !isStub {
		if ownNote != "" {
			fmt.Println(ownNote)
			fmt.Println()
		}
		fmt.Fprintf(os.Stderr, "No authored hint for `%s` yet. Re-run `sboot test %s` and read its failure evidence — it names what the check looked for and what it found instead.\n", target, stage)
		return 1
	}

	// The defaulted-target header (stderr — it is framing, not the hint): what
	// this run is about, and how to aim elsewhere.
	//
	// IT SAYS WHAT THE ROW'S STATE REALLY IS (2026-10-03 review round PL-11 /
	// D-LINUX-10, ledger G467). A bare hint points at the current task, and when
	// that task's test does not exist yet the last run printed its row "not
	// started" — so calling it "your failing check" contradicted the screen above
	// it, and the row that DID fail (a later task's) went unmentioned. A
	// not-started row says so, on a named hint as well as a defaulted one, and the
	// rows that ran and failed are offered by id.
	//
	// After a run that counted nothing (B115, G4313) the header says so instead: the row
	// is listed absent, but its test may have been entered (a panic inside it stops the
	// trail), so "found no test for it yet" would be false.
	notStarted := cn == nil && st.notStarted(r.course, stage, target)
	if cn != nil {
		fmt.Fprintln(os.Stderr, countedNothingHeader(stage, target))
		fmt.Fprintln(os.Stderr)
	} else if stageDefaulted || checkDefaulted || notStarted {
		p := painter(os.Stderr)
		line := p(ansiAmber, fmt.Sprintf("hint — %s · %s", stage, target))
		switch {
		case notStarted:
			line += p(ansiDim, " # not started — your last run found no test for it yet, so this is what it will check")
		case noTranscript:
			line += p(ansiDim, " # no check reported: nothing in your last run's transcript came from the course's tests")
		case checkDefaulted:
			line += p(ansiDim, " # your failing check; sboot hint <check> targets another")
		}
		fmt.Fprintln(os.Stderr, line)
		if notStarted {
			if ran := ranAndFailed(failing, st, r.course, stage, target); len(ran) > 0 {
				fmt.Fprintf(os.Stderr, "%s %s\n", p(ansiDim, "  failed in your last run:"),
					p(ansiGreen, fmt.Sprintf("sboot hint %s %s", stage, ran[0])))
				if len(ran) > 1 {
					fmt.Fprintf(os.Stderr, "  %s\n", p(ansiDim, fmt.Sprintf("(and %d more: %s)", len(ran)-1, strings.Join(ran[1:], ", "))))
				}
			}
		}
		fmt.Fprintln(os.Stderr)
	}

	if isStub {
		ask := st.bumpStubHint(r.course, stage, target, stubbed.sig())
		if err := st.save(); err != nil {
			debugf("could not save hint state: %v", err)
		}
		reveal := ""
		if passed, saved := st.labPassed(r.course, stage), savedSkeleton(r, stage); passed || saved != "" {
			reveal = hf.revealHint(stage, passed, saved)
		}
		fmt.Println(renderStubHint(stage, target, stubbed.where(run, r.tree), *stub, ask, stageStuckURL(r.course, stage), reveal))
		shown := hintShown{check: target, rung: ask, kind: "stub"}
		if ask > len(stubTiers(*stub)) {
			shown.rung = "past"
		}
		reportHintShown(r.course, stage, shown)
		return 0
	}

	// Advance the rung by one on every ask; monotonic per (course, stage, check).
	//
	// EXCEPT ON A NOT-STARTED ROW (2026-11-19, sprint 12 #198, #179's D-13 (a),
	// G2852). Its test has not run, so there is no failure yet to be helped with:
	// the ask is answered with the rung the learner has reached (rung 1 on a fresh
	// check) and spends nothing. Before, kernel-in-rust lab 04 over the starter
	// climbed `gdt.layout` to its debug ladder and past it on three asks, so the
	// first failure of the row met "You've seen every written hint". The rung is
	// first spent by an ask after the row has run and failed.
	//
	// AND ONLY ON A ROW THE ENGINE CAN VOUCH FOR (2026-11-20, D-13 reopened → (b),
	// G2855): a ktap, cmd or doctest row, the kinds that read `fail` once they
	// have run (holdsAtNotStarted). A static/serial/fb/vga partner row reads
	// `absent` while it fails, so it keeps 0.24.0's bump.
	//
	// AND ON A WHOLE-LAB ROW STILL WAITING ON ITS TASKS (2026-11-20, sprint 12 B-QA1
	// (a), G2888). The task list prints it "waits for every task", and the engine
	// records it failed, not absent, so the hold above never applied: at kir 04 state
	// 03 two named `sboot hint 04-gdt-tss df.on.ist` asks reached its debug ladder
	// before a line of lab 04 was written. It holds while no task row it waits on has
	// run and failed (ranAndFailed, the rows a not-started header offers), and climbs
	// from the first ask after one has.
	//
	// BUT NOT WHERE THE COURSE'S OWN TESTS DO NOT BUILD (2026-12-30, sprint 23, B391,
	// G8077). No task row on them can run until they do, so "once one of those tasks has
	// run and failed" never comes, and the hint held back is the one written for this
	// state (a signature that differs). The row's OWN stored evidence says so, in one of
	// the engine's two sentences (courseTestsDidNotBuild): it then climbs on every ask,
	// as in 0.24.0. A lab not begun whose course tests do not build yet reads the same,
	// and climbs too.
	//
	// NEITHER HOLD AFTER A RUN THAT COUNTED NOTHING (B115, 2026-12-15, G4313): a stated
	// exception, for those runs only. A kernel that panics or hangs inside a test makes
	// every run count nothing until it is fixed, and the trail keeps the panic line off
	// the terminal, so a held row would serve that learner one hint forever while `sboot
	// test` sent them back here — a loop, and less than 0.24.0 gave. The header already
	// says the run counted nothing, so a climbed hint does not pose as the diagnosis, and
	// a climb unlocks nothing beyond the ladder. notStarted is false then (above); the
	// pins G2852, G2855, G2876 and G2888 never meet such a run. Such climbs are not
	// spent: bumpRung notes where the row's ladder stood, and the next run that counts
	// puts it back there (state.go countedNothingRun.Before, B115 O1, G4314), so the
	// row's next real failure meets its ladder where it stood before those climbs.
	waiting := cn == nil && st.wholeLab(r.course, stage, target) && len(ranAndFailed(failing, st, r.course, stage, target)) == 0 &&
		!courseTestsDidNotBuild(st.evidence(r.course, stage, target))
	hold := holdNone
	switch {
	case waiting:
		hold = holdWholeLab
	case notStarted && holdsAtNotStarted(labCheckKinds(run, stage)[target]):
		hold = holdNotStarted
	}
	held := hold != holdNone
	var rung int
	if held {
		rung = st.peekRung(r.course, stage, target)
	} else {
		rung = st.bumpRung(r.course, stage, target)
		if err := st.save(); err != nil {
			debugf("could not save hint state: %v", err)
		}
	}

	// The evidence bridge: what the last graded run OBSERVED about this check
	// (state.go Evidence — `sboot test` writes it, this reads it), reduced to the
	// one authored line its selectors point at. "" whenever there is nothing
	// recorded or nothing matches, which renders the rung unchanged.
	observed := selectEvidence(entry.Evidence, st.evidence(r.course, stage, target))

	var stopped *string
	if held {
		if named, ok := st.stubPanic(r.course, stage); ok {
			stopped = &named
		}
	}
	start := ""
	if hold == holdWholeLab {
		start = taskHintTarget(failing, st, r.course, stage)
	}
	text := renderHintAt(stage, target, entry, rung, observed, stageStuckURL(r.course, stage), heldAsk{hold, start}, stopped,
		hf.revealHint(stage, st.labPassed(r.course, stage), savedSkeleton(r, stage)))
	if ownNote != "" {
		text = withOwnStubNote(text, ownNote)
	}
	fmt.Println(text)
	shown := hintShown{check: target, rung: rung, kind: "check"}
	if rung > len(hintTiers(entry)) {
		shown.rung = "past"
	}
	reportHintShown(r.course, stage, shown)
	return 0
}

// runErrorDownload is the reason hint answers a failed download under. It is never
// stored: state.json keeps "build" and says the rest in DownloadFailed.
const runErrorDownload = "download"

// blockedHintShown is the usage event for a hint that answered a run with no
// verdict and no build ladder: which of renderBlockedHint's branches spoke. A failed
// download sends none (no kind): the platform's list has no kind for it, and
// "build_unhinted" would count it as an error the course wrote no hint for.
func blockedHintShown(reason, buildOut string) hintShown {
	if reason == runErrorDownload {
		return hintShown{}
	}
	h := hintShown{check: buildCheck, rung: 0}
	switch {
	case reason == "build" && missingLinker(hostOS, buildOut):
		h.kind = "linker"
	case reason == "build" && isRustTooOld(buildOut):
		h.kind = "toolchain"
	case reason == "toolchain" || strings.HasPrefix(reason, "toolchain:"):
		h.kind = "toolchain"
	case reason == "engine":
		h.kind = "engine"
	default:
		h.kind = "build_unhinted"
	}
	return h
}

// hintTiers is the authored ladder for one check, in order: L1 always, L2 when
// authored. The length is the learner-facing denominator — a check with only L1
// shows `[hint 1 of 1]` and never promises a rung that does not exist.
func hintTiers(e hintEntry) []string {
	t := []string{e.L1}
	if e.L2 != "" {
		t = append(t, e.L2)
	}
	return t
}

// renderHint renders the rung-th ask (1-based) for a check — the faithful port
// of proto/hint.py's render(): a position header with a dynamic denominator, the
// authored body, an optional evidence line on the deepest rung, and a footer
// that always points somewhere: the next rung while one exists, then the next
// TOOL — `sboot explain`, and past the ladder what `sboot reveal` opens, where it
// has something new to open (revealHint) — plus the lab
// page's `#stuck` anchor (`stuckURL`), where the same chat lives with its
// context kept across turns. The ladder never dead-ends on "no more hints".
func renderHint(stage, checkID string, e hintEntry, rung int, observed, stuckURL string) string {
	return renderHintAt(stage, checkID, e, rung, observed, stuckURL, heldAsk{}, nil, revealHint(stage, false, ""))
}

// hintHold is why an ask serves the rung reached instead of climbing one.
type hintHold int

const (
	holdNone       hintHold = iota
	holdNotStarted          // the row's test has not run (D-13, G2852/G2855)
	holdWholeLab            // a whole-lab row waiting on its tasks (B-QA1 (a), G2888)
)

// heldAsk is how an ask is held, and for a whole-lab hold the task row the footer
// sends the learner to ("" when there is none).
type heldAsk struct {
	hold  hintHold
	start string
}

// taskHintTarget is the row a held whole-lab footer points at: defaultHintTarget
// over the failing rows that are not whole-lab rows ("" when none is), so at kir 04
// state 03 it is the row a bare `sboot hint` serves, `gdt.layout`.
func taskHintTarget(failing []string, st *guidanceState, course, stage string) string {
	var tasks []string
	for _, id := range failing {
		if !st.wholeLab(course, stage, id) {
			tasks = append(tasks, id)
		}
	}
	if len(tasks) == 0 {
		return ""
	}
	return defaultHintTarget(tasks)
}

// appendStubStop adds the held footer's stub sentence when the last run stopped
// at a `not yet implemented` panic (stopped != nil), and names the task the panic
// named when it named one (#182's (c), G2875). Conditioned on what the run
// printed, for every course; the named text is the learner's own kernel's.
//
// On a whole-lab hold (B-QA1 (a), G2888) the sentence drops its "not started —"
// lead: the footer above it says the row waits for every task, and `sboot test`
// shows the row ✗, so the lead would contradict the line before it about the same
// row (the TL's review of the hold, F1). A not-started hold keeps it (G2875).
func appendStubStop(out []string, stopped *string, h heldAsk) []string {
	if stopped == nil {
		return out
	}
	const sentence = "if your last `sboot test` stopped at a `not yet implemented` panic, your code may be right so far: write the task it names."
	if h.hold == holdWholeLab {
		out = append(out, sentence)
	} else {
		out = append(out, "not started — "+sentence)
	}
	if *stopped != "" {
		out = append(out, fmt.Sprintf("  it named: %q", *stopped))
	}
	return out
}

// renderHintAt is renderHint for an ask that may not climb: on a not-started row
// (D-13 (a)) or a whole-lab row waiting on its tasks (B-QA1 (a)) asking again serves
// the same rung, so the footer says when the next one opens instead of "run it again
// for the next one". `stopped`, on a held ask only, is what the last run's `not yet
// implemented` panic named (nil: the run printed none; "": it named nothing). `reveal`
// is the line past the ladder ends on (revealHint).
func renderHintAt(stage, checkID string, e hintEntry, rung int, observed, stuckURL string, h heldAsk, stopped *string, reveal string) string {
	held := h.hold != holdNone
	tiers := hintTiers(e)
	n := len(tiers)
	if rung <= n {
		out := []string{
			fmt.Sprintf("[hint %d of %d · %s]", rung, n, checkID),
			"",
			strings.TrimRight(tiers[rung-1], " \t\r\n"),
		}
		// The evidence-selected line: the one part of the deepest rung that is
		// chosen per run rather than fixed. The TEXT is still authored — what the
		// learner's evidence decides is WHICH authored line, never the words —
		// so the never-echo-the-rubric rule is enforced at authoring time here,
		// exactly as it is for the rung above it. See selectEvidence.
		if rung == n && observed != "" {
			out = append(out, "  → Your evidence: "+observed)
		}
		out = append(out, "")
		if rung < n {
			suffix := ""
			if rung+1 == n && e.L2 != "" {
				suffix = " — the debug ladder"
			}
			switch {
			case h.hold == holdWholeLab:
				line := fmt.Sprintf(
					"this check waits for every task in the lab — its next hint (%d of %d%s) opens once one of those tasks has run and failed.",
					rung+1, n, suffix)
				if h.start != "" {
					line += fmt.Sprintf(" Start with `sboot hint %s %s`.", stage, h.start)
				}
				out = append(out, line)
				out = appendStubStop(out, stopped, h)
			case held:
				out = append(out, fmt.Sprintf(
					"the next one (%d of %d%s) opens once this check has run and failed: `sboot test %s` first.",
					rung+1, n, suffix, stage))
				out = appendStubStop(out, stopped, h)
			default:
				out = append(out, fmt.Sprintf(
					"run it again for the next one (%d of %d%s).", rung+1, n, suffix))
			}
		} else {
			if held {
				out = appendStubStop(out, stopped, h)
			}
			out = append(out,
				"that's the last written hint. next: `sboot explain "+stage+" "+checkID+"` — the AI tutor,",
				"with this run's evidence attached (`--here` answers in this terminal).",
				"or the same chat on this lab's page:",
				"  "+stuckURL)
		}
		return strings.Join(out, "\n")
	}
	// Past the authored ladder: keep pointing at real next moves — the learner's
	// own evidence, then the same #stuck page.
	// COURSE-NEUTRAL, deliberately: "the first byte or pixel that diverged" was
	// kernel-in-rust's framebuffer talking, printed to every course by a message that
	// belongs to none of them (dogfood F01-6 — `rust-for-systems` has no pixels, and its
	// evidence is an assert_eq! diff). What every check's evidence does have is a
	// thing it looked for and a thing it found.
	return withRevealHint(fmt.Sprintf(
		"[%s] You've seen every written hint for this check.\n"+
			"── Re-run `sboot test %s` and read the failure evidence closely — "+
			"it names what the check looked for and what it found instead.\n"+
			"── `sboot explain %s %s` takes it to the AI tutor with that evidence attached "+
			"(or the same chat on this lab's page: %s).",
		checkID, stage, stage, checkID, stuckURL), reveal)
}

// revealHint is the line for a lab of this course: none where it has no reveal.
func (hf hintsFile) revealHint(stage string, passed bool, saved string) string {
	if containsString(hf.NoReveal, stage) {
		return ""
	}
	return revealHint(stage, passed, saved)
}

// withRevealHint ends a spent ladder's answer on its reveal line, when it has one.
func withRevealHint(text, reveal string) string {
	if reveal == "" {
		return text
	}
	return text + "\n" + reveal
}

// revealHint is the line every ladder ends on once its written hints are spent: what
// `sboot reveal` opens from where the learner stands (P106; the PM's words, 2026-12-22,
// G5039). Before a pass that is the skeleton, named with its mark; after one it is the
// reference, which marks nothing. It names no weekly number: the hint works offline and
// cannot know it. `saved` is the folder of a skeleton already on this machine
// (savedSkeleton), "" for none: before a pass the line then says where it is, and speaks
// of the copy, never of the learner's record (B206, G5065).
func revealHint(stage string, passed bool, saved string) string {
	if passed {
		return "── You've passed this lab: `sboot reveal " + stage + "` opens the course's full reference to compare " +
			"with yours, or names the day the next one opens. It marks nothing."
	}
	if saved != "" {
		return "── This lab's skeleton is already on this machine: " + saved + "\n" +
			"   Read it beside your code, then take your question to `sboot explain`, above. " +
			"The full reference stays closed until `sboot submit` passes this lab."
	}
	return "── Still stuck? `sboot reveal " + stage + "` shows this lab's skeleton: the signatures and types, " +
		"with the bodies left out. Opening it marks the lab solution-assisted on your record; it never blocks " +
		"completing it."
}

// umbrellaSuffix marks a lab's WHOLE-SUITE check — `<lab>.suite` by the convention
// every rubric in the corpus follows ("the whole suite is green", authored with a
// has_all that names the other checks' subjects).
//
// It fails whenever any narrower check does, and it sorts early in every rubric, so
// before 2026-08-23 a bare `sboot hint` picked it essentially every time (dogfood
// F01-5). Its authored hint can only be about the SUITE — are the tests named right,
// did they all run — which is almost never what the learner got wrong, while the
// specific check's hint is about the actual failure and was one command away.
const umbrellaSuffix = ".suite"

// ranAndFailed is the failing set without the rows the last run read as not
// started, without its whole-lab rows, and without `except` — the rows a learner
// can be offered as "this one actually failed", in the recorded order.
//
// A WHOLE-LAB ROW IS NEVER OFFERED (2026-11-19, sprint 12 #198, D-12, G2851). The
// task list printed it "waits for every task": it fails because the tasks are not
// done, which is not a failure of its own. kernel-in-rust lab 04 over the starter
// offered `df.on.ist` as "failed in your last run" under a task that had not begun.
func ranAndFailed(failing []string, st *guidanceState, course, stage, except string) []string {
	var out []string
	for _, id := range failing {
		if id != except && !st.notStarted(course, stage, id) && !st.wholeLab(course, stage, id) {
			out = append(out, id)
		}
	}
	return out
}

// defaultHintTarget picks which failing check a bare `sboot hint` answers: the first
// SPECIFIC one, falling back to verdict order when every failing check is an
// umbrella (a suite that did not run at all, which is then the honest answer).
func defaultHintTarget(failing []string) string {
	for _, id := range failing {
		if !strings.HasSuffix(id, umbrellaSuffix) {
			return id
		}
	}
	return failing[0]
}

// courseTestsDidNotBuild reports whether a row's evidence is, whole, one of the engine's
// two sentences for a course crate that did not build against the learner's code
// (grader/cmdrun.go observeCmd). Equality, never a fragment: any other evidence leaves
// the whole-lab hold as it is. hint_rungs_test.go G8077 reads both sentences out of
// cmdrun.go, so an engine that rewords either turns that pin red.
func courseTestsDidNotBuild(evidence string) bool {
	switch evidence {
	case "the course's own tests do not build against your code yet",
		"the course's own tests do not build: the compiler reports an error in your own code":
		return true
	}
	return false
}

// noTranscriptMark is the engine's Layer-0 sentence for a run whose transcript holds
// no `# sboot nonce` line (grader/nonce.go nonceGate): the course's tests never
// reached the serial line, so every row failed on that one fact and none of them
// says anything about its own code. hint_test.go G2538 reads nonce.go to hold this
// substring to the engine's wording.
const noTranscriptMark = "transcript has no `# sboot nonce` line"

// The engine's other Layer-0 sentences for a booted run in which nothing from the
// course's tests reached the grader (grader/guidance.go observeCheck). A rubric with
// the nonce gate hears the first only: its gate speaks before the other two, which a
// rubric without it hears. hint_test.go G4312 reads each out of guidance.go, so an
// engine rewording turns that pin red rather than the record going quiet.
const (
	// The L21 gate: a capture with nothing in it — no serial byte, no VGA text, no
	// reset, no framebuffer. The nonce gate never speaks for it (runGated).
	neverRanMark = "your kernel never ran — the capture records no serial output"
	// A transcript that holds no boot marker: the kernel reset, or stopped, before
	// its entry point, where the course's tests start.
	resetBeforeEntryMark  = "your kernel reset before reaching kernel_entry"
	neverReachedEntryMark = "your kernel never reached kernel_entry"
)

// nothingArrived reports whether a row's Layer 0 is one of the engine's sentences
// for a run in which nothing from the course's tests arrived: the nonce gate's
// (noTranscriptMark) or one of the three above. What state.go NoTranscript records.
func nothingArrived(evidence string) bool {
	for _, m := range []string{noTranscriptMark, neverRanMark, resetBeforeEntryMark, neverReachedEntryMark} {
		if strings.Contains(evidence, m) {
			return true
		}
	}
	return false
}

// ── A run that counted nothing (B115, 2026-12-15, G4313) ───────────────────────────
//
// The engine's RUN GATE (grader/nonce.go runGate: the nonce, then the breakpoint trail)
// fails every row that reads the capture with one sentence when nothing the kernel
// reported can be tied to this run or came from the course's runner: kernel-in-rust's
// session line wrong, doubled or missing its grader nonce, the trail's runner record
// missing, stopped (a kernel that panicked or hung inside a test) or invalid. The kernel
// PRINTED something, so it is not a run where nothing arrived (nothingArrived keeps
// those, G4312), and every row is listed `absent`, so before this the bare hint said
// "not started — your last run found no test for it yet" about a test that was entered.
//
// Since B160 (2026-12-19) the engine SAYS so: one LBX_GATE record per gated run
// (grader/protocol.go; parseVerdict copies it onto every check), and countedNothing reads
// the run off it. The literals below are the FALLBACK, for an engine from before the
// record (met offline over an older cache, or after an engine rollback): the CLI reads
// the sentence, matched WHOLE, and a fragment ("can count", "cannot count", "no result
// in it counts") is never enough, because sentences on runs that DID count carry those.
// Each literal is what an engine that already exists wrote, held to RECORDED runs of
// those engines (testdata/verdict/old-engine-gates/, hint_gaterecord_test.go G4685), not
// to grader/ source: those engines never change, so these literals never need to, and
// an engine sentence may be reworded freely (the record carries the fact).
const (
	// nonce.go nonceGate: the run carries no nonce from the grader (course files too
	// old to hand one to the guest).
	gateNoGraderNonce = "this run carries no nonce from the grader, so nothing your kernel reported " +
		"can be tied to it and no result in it counts. Run `sboot fetch`, then run again."
	// nonce.go nonceGate: more than one session line; the count sits between the two.
	gateNonceLinesHead = "this run's transcript has "
	gateNonceLinesTail = " `# sboot nonce` lines; one run prints exactly one, so nothing in it can be " +
		"tied to this run and no result in it counts."
	// nonce.go nonceGate: a session line whose nonce is not this run's; the learner's own
	// line, Debug-quoted, sits between the two.
	gateWrongNonceHead = "your run printed \"# sboot nonce "
	gateWrongNonceTail = "\", which is not the nonce this run was given — a transcript from another run " +
		"cannot count, so no result in it does."
	// trail.go trailGate: no trail at all (course files too old to record one).
	gateNoTrail = "this run carries no record of the course's test runner, so nothing your kernel " +
		"reported can count. Run `sboot fetch`, then run again."
	// trail.go trailGate: every test ran and reported, the course's halt never came.
	gateTrailNoHalt = "every course test ran and reported, but your kernel did not reach the course's " +
		"halt after `# sboot end` — twice, up to 10 s each. Something in your kernel stops or " +
		"spins after the last test (the course halts the machine straight after `# sboot end`). " +
		"If your machine was very busy, run again; otherwise this run counts nothing."
	// trail.go trailGate: the stopped and the invalid trail share this lead, then the
	// trail's own reason (CheckTrail's Why), then one of the two tails.
	gateTrailHead        = "the grader watches the course's own test runner while your kernel runs, and "
	gateTrailStoppedTail = ". Your kernel stopped or hung before the course's tests finished, so this run counts " +
		"nothing — fix the hang first."
	gateTrailInvalidTail = ", so no result in this run counts. The course's tests run inside its runner: a " +
		"result that did not come from there is not one."
)

// gateTrailStopped is CheckTrail's reasons for a trail that STOPPED (TrailVerdict
// Stopped), which trailGate puts before gateTrailStoppedTail; gateTrailInvalid its
// reasons for a trail that is not valid, before gateTrailInvalidTail. Every one is a
// literal of grader/trail.go's, and the test holds both lists to that file whole.
var (
	gateTrailStopped = []string{
		"the course's test runner never started",
		"the course's test runner stopped in the middle of a test",
		"the kernel stopped before the course's test runner finished",
	}
	gateTrailInvalid = []string{
		"its record of the course's test runner is not one this grader reads",
		"the course's test runner was not found in the kernel that booted",
		"its anchors table is malformed",
		"the course's test runner was entered more often than any run enters it",
		"the course's test runner was not the first of its code to run",
		"the course's test runner did not end the way it ends",
		"a test was entered from somewhere other than the course's test runner",
		"a result was recorded under another test's name",
		"a result was recorded for a test that never ran",
		"the course's test runner did not run the way it runs",
		"a test ran, and the course's recorder was not what ran after it",
		"the course's recorder was called out of order",
	}
)

// runGateSentence reports whether a row's Layer 0 is, whole, one of the engine's
// run-gate sentences above. The no-session-line sentence (noTranscriptMark) is not one
// of them: a run whose session line never came is a run where nothing arrived.
func runGateSentence(s string) bool {
	switch s {
	case gateNoGraderNonce, gateNoTrail, gateTrailNoHalt:
		return true
	}
	for _, why := range gateTrailStopped {
		if s == gateTrailHead+why+gateTrailStoppedTail {
			return true
		}
	}
	for _, why := range gateTrailInvalid {
		if s == gateTrailHead+why+gateTrailInvalidTail {
			return true
		}
	}
	if mid, ok := between(s, gateNonceLinesHead, gateNonceLinesTail); ok {
		// The count of session lines: two or more, in digits.
		return mid != "" && strings.Trim(mid, "0123456789") == ""
	}
	if mid, ok := between(s, gateWrongNonceHead, gateWrongNonceTail); ok {
		// The rest of the learner's session line, as the engine Debug-quotes it
		// (grader rustDebugString): every `"` and `\` in it escaped, so it cannot end
		// the quote early.
		return !strings.Contains(strings.NewReplacer(`\\`, "", `\"`, "").Replace(mid), `"`)
	}
	return false
}

// between is the text of s between head and tail when s is exactly head + it + tail.
func between(s, head, tail string) (string, bool) {
	if len(s) < len(head)+len(tail) || !strings.HasPrefix(s, head) || !strings.HasSuffix(s, tail) {
		return "", false
	}
	return s[len(head) : len(s)-len(tail)], true
}

// The LBX_GATE record's values this binary knows (grader/protocol.go GateCountedNothing,
// GateNothingArrived; the CLI release policy §6). Every other value, the server's
// "untrusted" and any word a later engine adds, reads as counted nothing: a new reason
// an engine refuses a run for must reach a released binary as the counted-nothing header,
// never as the "not started" loop B115 ended.
const (
	gateRecordCountedNothing = "counted-nothing"
	gateRecordNothingArrived = "nothing-arrived"
)

// countedNothing is the run's gate sentence when the run COUNTED NOTHING, else "".
//
// With the engine's LBX_GATE record (B160): its value decides — "nothing-arrived" is not
// counted nothing (G4312's no-output path keeps those runs), any other value is — and
// the sentence is the Layer 0 the most failing rows share (every gated row carries the
// gate's, the first such row's on a tie). No text match and no rule about the other rows:
// the engine already knows which rows the gate failed.
//
// Without it (an engine from before the record), read off the sentences: at least one
// row with an id failed, none passed, no row's Layer 0 is a sentence for a run where
// nothing arrived (ruled out first), and every failing row's Layer 0 is the same run-gate
// sentence (runGateSentence). "None passed" stands in for "every row that reads the
// capture": every rubric that arms the gate today reads only the capture
// (hint_countednothing_test.go's census), so a row that passed counted something and the
// header would not be true.
func countedNothing(checks []localCheck) string {
	if len(checks) > 0 && checks[0].gated {
		if checks[0].gate == gateRecordNothingArrived {
			return ""
		}
		return gatedSentence(checks)
	}
	text := ""
	for _, c := range checks {
		if c.id == "" {
			continue
		}
		if c.pass || nothingArrived(c.evidence) {
			return ""
		}
		if text == "" {
			text = c.evidence
		} else if c.evidence != text {
			return ""
		}
	}
	if !runGateSentence(text) {
		return ""
	}
	return text
}

// gatedSentence is the Layer 0 the most failing id-carrying rows share (on a tie, the
// one that reached that count first in rubric order), "" when no such row carries one:
// on a run with an LBX_GATE record, the gate's sentence (every row the gate failed
// carries it whole).
func gatedSentence(checks []localCheck) string {
	count := map[string]int{}
	best := ""
	for _, c := range checks {
		if c.id == "" || c.pass || c.evidence == "" {
			continue
		}
		count[c.evidence]++
		if best == "" || count[c.evidence] > count[best] {
			best = c.evidence
		}
	}
	return best
}

// countedNothingHeader is the stderr header of every `sboot hint` answer after a run
// that counted nothing, bare (target "") and named.
func countedNothingHeader(stage, target string) string {
	p := painter(os.Stderr)
	what := "hint — " + stage
	if target != "" {
		what += " · " + target
	}
	return p(ansiAmber, what) + p(ansiDim, " # your last run counted nothing")
}

// renderCountedNothing is a bare `sboot hint`'s answer after a run that counted nothing
// (B115): the engine's whole Layer 0, as `sboot test` printed it, then where to get
// help — a check's own hints by name, the run's serial log, the lab page's Stuck?
// panel. It opens no hint and spends none. The words are the PM's (2026-12-15,
// pm/1215-run-counts-nothing/answer3.md). `serialLog` is "" when the run left no log,
// or the file is no longer the one it left (countedNothingLog): the log line says the
// file is THAT run's output, so it prints only then. The page line always prints, so
// "If you need help:" always has a list under it.
func renderCountedNothing(stage string, cn *countedNothingRun, serialLog, stuckURL string) string {
	out := []string{cn.Text, "",
		"Fix that first, then run `sboot test " + stage + "` again. If you need help:"}
	if len(cn.Rows) > 0 {
		// Whose checks they are (B119 Q4, G4687): the current task's on a listed run,
		// else the lab's — a lab with no task list, a run under `--checks`, or a
		// current task that owns none of the failing rows.
		whose := "this lab's checks:"
		if cn.Task {
			whose = "this task's checks:"
		}
		out = append(out,
			"a check's own hints: `sboot hint "+stage+" <check>` — "+whose,
			"  "+strings.Join(cn.Rows, ", "))
	}
	if serialLog != "" {
		// The engine's whole serial capture of that run, as it arrived (grade.go
		// writeSerialLog): the panic message the trail keeps off the terminal is in it.
		out = append(out, "everything your kernel printed in that run, a panic message included if there was one:", "  "+serialLog)
	}
	out = append(out, "or this lab's page, under Stuck?:", "  "+stuckURL)
	return strings.Join(out, "\n")
}

// runSerialLog is where the engine saved the last run's whole serial output under this
// run dir (grader/cmd/sboot-judge seriallog.go serialLogPath: <run>/build/serial.log),
// spelled as `sboot test` printed it under its score (engineSerialLogDisplay), or ""
// when the run dir holds none. It is per course, not per lab: the newest run of any
// lab of the course left it, so the bare hint names it through countedNothingLog,
// only while it is still the file the run that counted nothing left.
func runSerialLog(run string) string {
	p := serialLogPath(run)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return engineSerialLogDisplay(p, hostOS, os.Getenv)
}

// The engine's spelling of the serial log's path (grader/cmd/sboot-judge/seriallog.go,
// copied whole under these names: the CLI cannot link the engine, and the bare hint
// must name the file as `sboot test` did, `$SBOOT_CACHE_DIR`, `~` and quoting alike).
// hint_countednothing_test.go holds the four to the engine's source, byte for byte.
func engineSerialLogDisplay(p, goos string, getenv func(string) string) string {
	type base struct{ dir, name string }
	bases := []base{{getenv("SBOOT_CACHE_DIR"), "$SBOOT_CACHE_DIR"}}
	if goos == "windows" {
		bases = append(bases, base{getenv("LOCALAPPDATA"), "$env:LOCALAPPDATA"}, base{getenv("USERPROFILE"), "~"})
	} else {
		bases = append(bases, base{getenv("XDG_DATA_HOME"), "$XDG_DATA_HOME"}, base{getenv("HOME"), "~"})
	}
	sep := "/"
	if goos == "windows" {
		sep = `\`
	}
	for _, b := range bases {
		if b.dir == "" || !filepath.IsAbs(b.dir) {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(b.dir), p)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if engineShellPlain(rel) {
			return b.name + sep + rel
		}
		name := b.name
		if name == "~" {
			name = "$HOME"
		}
		return `"` + name + sep + engineQuoteBody(rel, goos) + `"`
	}
	if engineShellPlain(p) {
		return p
	}
	return `"` + engineQuoteBody(p, goos) + `"`
}

func engineShellPlain(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
			strings.IndexByte("/\\._-+@%,=:", c) >= 0) {
			return false
		}
	}
	return s != ""
}

func engineQuoteBody(s, goos string) string {
	if goos == "windows" {
		return s
	}
	return engineShellEscapeDQ(s)
}

func engineShellEscapeDQ(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte("\"\\$`", s[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ambientNoOutput is the course's authored no-output entry for this lab: a hints.json
// key `<seg>.no_output` (or `.no-output`) that is not one of the failing rows and
// shares its first segment with one of them — the web's ambient-hint rule
// (lib/data.ts stageHints, components/grading-ladder.tsx). "" when the course
// authors none.
func ambientNoOutput(hf hintsFile, failing []string) string {
	for _, id := range failing {
		seg, _, _ := strings.Cut(id, ".")
		for _, k := range []string{seg + ".no_output", seg + ".no-output"} {
			if _, ok := hf.Checks[k]; ok && !containsString(failing, k) {
				return k
			}
		}
	}
	return ""
}

// noCheckTarget is the course's no-output entry after a run with NOTHING on the wire
// (QA UX lap 2 UXL2-1, G2538): kernel-in-rust lab 02 before task 4, where every
// result travels over the learner's own write_str. Answering the first failing row
// ("operands swapped…") blamed code that was right. The course's no-output entry is
// the honest answer. Whether the run's transcript arrived is the run's own record
// (state.go NoTranscript, transcriptMissing): the engine's nonce-gate sentence, or
// its sentence for an empty capture or a kernel that never reached its entry point
// (nothingArrived, G4312), in any row's evidence, an absent row's included. "Every
// failing row absent" is NOT that fact: the engine lists a failing serial, fb, vga
// or static partner row `absent` (G2845), so kernel-in-rust lab 02 at 5/6 with only
// its line-ending row failing read as a run with nothing on the wire (BVL13-1,
// G4299; G4300). "" when
// the run's transcript arrived, nothing failed, or the course authors no such
// entry. The one reading of a run that bare `sboot hint` (its target) and bare
// `sboot`'s lab row ("no check reported", UXL3-1, G2828) share.
func noCheckTarget(st *guidanceState, hf *hintsFile, course, stage string, failing []string) string {
	if hf == nil || len(failing) == 0 {
		return ""
	}
	if !st.transcriptMissing(course, stage, failing) {
		return ""
	}
	return ambientNoOutput(*hf, failing)
}

// failureKind is the coarse kind of failure a check's recorded Layer-0 evidence
// (grader/guidance.go Observe) describes: what restarts the hint ladder on a kind
// the check has not shown before (state.go RungKinds, D-LINUX-6, G2829). "" for no
// evidence, which never restarts it. Only the class is kept, never the text: two
// different `not ok` lines are one kind, so the ladder climbs across them as it
// always has. The engine's sentence comes first and the learner's own line it
// quotes after it ("your kernel reported its own failure: not ok 3 … panicked"), so
// the kind is the one whose words appear EARLIEST — a quoted line never outranks
// the sentence that quotes it.
func failureKind(evidence string) string {
	if evidence == "" {
		return ""
	}
	if strings.Contains(evidence, noTranscriptMark) {
		return "no-output"
	}
	kind, at := "other", len(evidence)
	for _, k := range []struct{ kind, words string }{
		{"not-ok", "ran to its end"},
		// A session that ended without the line its lab's run waits for (G4173):
		// nothing hung or panicked by the engine's account and the check failed on
		// the output, as with "ran to its end", so a ladder climbing on not-ok keeps
		// climbing across the two.
		{"not-ok", "test session ended"},
		{"not-ok", "reported its own failure"},
		{"not-ok", "reported this check's failure"},
		{"not-ok", "not ok"},
		{"panic", "panicked"},
		{"panic", "on a panic"},
		{"hang", "hung, looped"},
		// A run its lab's limit cut (grader/twoclocks.go timeRanOutText; G7007). It opens the
		// sentence, so the learner's own last line, quoted after it, never decides the kind.
		{"hang", "Time ran out: this lab stops a run"},
	} {
		if i := strings.Index(evidence, k.words); i >= 0 && i < at {
			kind, at = k.kind, i
		}
	}
	return kind
}

// allNotStarted reports whether every failing row of the last run was listed
// `absent`. That is not "no test of the lab ran": the engine also lists a failing
// serial, fb, vga or static partner row absent (G2845). Read only by
// transcriptMissing, for a state recorded by a CLI before last_no_transcript, which
// keeps that CLI's reading of it.
func allNotStarted(st *guidanceState, course, stage string, failing []string) bool {
	for _, id := range failing {
		if !st.notStarted(course, stage, id) {
			return false
		}
	}
	return len(failing) > 0
}

// renderBlockedHint answers a `sboot hint` whose last run produced no verdict: the
// build failed, or the toolchain could not start it. There is no authored ladder for
// either (a hint is per check, and no check ran), so this points at the only evidence
// that exists — the compiler's own output, or the missing tool.
//
// `buildOut` is what the build itself printed (state.go BuildOut), and it splits the
// build-failed branch in two. "Fix the FIRST error" is the right answer to a compile
// error and the WRONG one to `linker cc not found`: the learner of lab 00 has written
// no code, and the first error is the operating system's. So a build whose output
// carries a missing-linker signature is answered as the toolchain problem it is
// (toolchain.go) — the same shape the `toolchain:` reason already used, because it is
// the same fact discovered one classifier later.
func renderBlockedHint(r repo, stage, reason, buildOut, stuckURL string) string {
	out := []string{"[hint — nothing was graded]", ""}
	once := "once it builds"
	switch {
	case reason == "build" && missingLinker(hostOS, buildOut):
		once = "once that is installed"
		out = append(out,
			"Your last `sboot test "+stage+"` never reached a check: the build found no linker on your machine,",
			"so that run scored nothing. That is your machine, not your code.") // that run alone: she may have scored the lab before (G6997)
		out = append(out, "")
		out = append(out, linkerHint(hostOS)...)
	case reason == "build" && isRustTooOld(buildOut):
		once = "once that is sorted"
		old, _ := rustTooOld(buildOut)
		out = append(out,
			"Your last `sboot test "+stage+"` never reached a check: cargo says "+old.what()+".",
			"That run scored nothing.",
			"")
		out = append(out, oldRustHint(old, rustChannel(r.dir))...)
	case reason == runErrorClangFailed:
		once = "once that is fixed"
		clang := failedClang(buildOut)
		out = append(out,
			"Your last `sboot test "+stage+"` never reached a check, so it scored nothing.",
			fmt.Sprintf(clangFailedHint, clang),
			"")
		out = append(out, clangFailedLines(clang)...)
	case reason == "toolchain" || strings.HasPrefix(reason, "toolchain:"):
		once = "once nothing is in the way"
		// "" when the launch error did not name an executable — installHint has an
		// honest answer for that case too, so it is passed through unchanged.
		tool := strings.TrimPrefix(strings.TrimPrefix(reason, "toolchain"), ":")
		what := "the build could not be started"
		if tool != "" {
			what = "`" + tool + "` could not be started or was not found"
		}
		install := installHint(tool, rustChannel(r.dir))
		if tools := strings.Split(tool, "+"); len(tools) > 1 && isCTool(tools[0]) {
			what = "`" + strings.Join(tools, "` and `") + "` could not be started or were not found"
			install = cInstallHint(tools)
		}
		out = append(out,
			"Your last `sboot test "+stage+"` never reached a check, so it scored nothing.",
			"What `sboot` saw: "+what+". That is your machine, not your code.",
			"Fix that first, then run `sboot test "+stage+"` again: if something else is wrong too, that run says what.")
		for _, l := range install {
			out = append(out, "  "+l)
		}
		if !sentToWSL2(tool) && !isCTool(strings.Split(tool, "+")[0]) {
			out = append(out, "  "+newTerminalNote())
		}
	case reason == runErrorDownload:
		// Whole as it stands: no footer about red checks or the tutor, neither of which
		// a failed download needs. "Recorded": a submit's local check is recorded as a test
		// is, and `submit --force`, `run` and `debug` record nothing (B206).
		return strings.Join(append(out,
			"The last test `sboot` recorded for "+stage+" stopped because something it needs could not be downloaded, so it scored nothing. Your code did not cause that.",
			downloadRetryLine("test", stage)), "\n")
	case reason == "engine":
		// The engine stopped with no verdict (G238): it refused the learner's files, or it
		// failed on its own side (a test machine that never reached the kernel, G7013). It
		// printed the reason and what to do, and this is deliberately not a second copy of
		// that text: nothing records it, and a paraphrase of a message we did not read would
		// be a guess, as would "it refused this lab" or "it names the file". What the hint
		// owes is the honest shape of the run, so the ladder stops answering the failure
		// BEFORE this one.
		once = "once that is sorted"
		out = append(out,
			"Your last `sboot test "+stage+"` never reached a check, so that run scored nothing.",
			"",
			"It printed why, and what to do next, when you ran it. Re-run `sboot test "+stage+"`",
			"to read that message again.")
		// buildOut: the refusal's lines that name a Cargo.toml in a folder of hers (state.go
		// BuildOut, second meaning). Which file it is, she knows and sboot does not: "If".
		if buildOut != "" {
			out = append(out, "",
				"If it names a Cargo.toml that you added and no lab asks for: sboot reads every Cargo.toml in",
				"`"+r.treeName()+"/`, even one cargo never opens. That is a limit of our tests, not a fault in your code.",
				"Move that project out of `"+r.treeName()+"/`, next to it for example, and test again.")
			// A C course's project has no root Cargo.toml: there no list could still name it.
			if fileExists(filepath.Join(r.dir, r.treeName(), "Cargo.toml")) {
				out = append(out, "If `members` in `"+r.treeName()+"/Cargo.toml` still lists that project, take its name off the list too.")
			}
		}
	default:
		out = append(out,
			"Your last `sboot test "+stage+"` stopped at the build, so no check ran and there is",
			"no failing check to hint at yet.",
			"",
			"The compiler's own output is the hint here, and it is above that failed run: fix the",
			"FIRST error and re-run — the ones after it are often its consequences.")
	}
	out = append(out, "",
		once+", `sboot test "+stage+"` scores the checks and `sboot hint "+stage+"` picks up",
		"whichever one is red.",
		"more help — `sboot explain "+stage+"` (the AI tutor; `--here` answers in this terminal),",
		"or the same chat on this lab's page:",
		"  "+stuckURL)
	return strings.Join(out, "\n")
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
