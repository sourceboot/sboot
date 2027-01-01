// Local guidance state: how many times in a row each check has failed.
//
// The failure-guidance ladder (the failure-guidance spec) escalates to Layer 2 —
// the full likelihood-ordered debug ladder — on the THIRD CONSECUTIVE failure of
// the SAME check in `sboot test`. Two attempts is normal iteration; three is
// stuck. Per check, not per stage: flailing across three different problems must
// not burn the escalation. Reset on pass, so the ladder tracks being stuck now
// rather than having once been stuck.
//
// The CLI owns this, not the grader. The grading engine is handed a tier cap and
// stays historyless — the same separation that lets the judge run next to untrusted
// code on the server, and it keeps the threshold tunable here rather than in the
// engine both ends share.
//
// WHERE IT LIVES: ~/.config/sboot/state.json (%AppData%\sboot\ on Windows), never
// a dotfile in the workspace. Under the learner-owned-repo model (`gh repo create`,
// the workspace-split design) the workspace becomes a repo they push and show
// people, so it stays free of our bookkeeping.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// l2Threshold is the number of consecutive failures of one check that earns
// Layer 2. Local, so it is tunable without a deploy.
const l2Threshold = 3

// stateVersion stays 1 even though the file has grown fields since (hint_rungs,
// last_failed — the v2 pull ladder, 2026-08-13). The file is append-only like
// every wire shape here: an old file simply lacks the new maps, and a NEW field
// must never require a bump — loadState discards a file whose version it does
// not recognise, so bumping would wipe every learner's ladder counters on
// upgrade (and a downgraded binary would wipe the rungs on its next save).
// Bump only for a change an old reader would MISREAD, not merely miss.
const stateVersion = 1

// rulesVersion is the marker for a change in what a field MEANS that an older
// file cannot carry: stateVersion cannot move for it (above), so the file says
// which rules its bookkeeping was written under, and loadState repairs a file
// written under older ones, once (upgradeRules).
//
//	0 (absent)  before sboot-v0.24.0
//	1           sboot-v0.24.0, sprint 11 #157: `last_red_stage` is read on a lab
//	            the account holds verified too (G2611/G2612)
//
// An older binary ignores the key and drops it on its next save, which is right:
// what it writes is bookkeeping under the old rules, and the next load repairs it.
const rulesVersion = 1

type guidanceState struct {
	Version int `json:"version"`
	// The rules this file's bookkeeping was written under (rulesVersion); 0 for a
	// file from before sboot-v0.24.0. Written by every save.
	RulesVersion int `json:"rules_version,omitempty"`
	// "course/stage/check-id" -> consecutive failures. A row is deleted the moment
	// its check passes, so the file stays small and self-pruning.
	Fails map[string]int `json:"consecutive_failures"`
	// "course/stage/check-id" -> highest hint rung revealed by `sboot hint`
	// (the failure-guidance spec "Failure guidance v2"). MONOTONIC, deliberately
	// never reset on pass — the v2 spec ratified exactly this ("one monotonic
	// per-check marker … that never needs reset"): the rung records how much
	// authored help has been REVEALED, and un-revealing text someone has read is
	// not a thing; a passing check cannot be hinted anyway (runHint refuses), so
	// reset would only ever re-gate a learner who regressed back into the same
	// hole. Contrast Fails above, which measures being stuck NOW and so clears.
	// Two exceptions: a new failure kind (RungKinds, below), and rungs climbed while
	// the lab's last run counted nothing, put back by the next run that counts
	// (countedNothingRun.Before, G4314).
	Rungs map[string]int `json:"hint_rungs,omitempty"`
	// "course/stage/check-id" -> every KIND of failure (failureKind: a panic, a
	// `not ok` the kernel reported, a hang, no transcript) the check has shown when
	// its rung climbed, in the order first seen. The ladder restarts at rung 1 ONCE
	// PER NEW KIND (D-LINUX-6, sprint 12 #188, G2829): the kir W4 review's learner
	// asked for hint 1 at the starter's panic and met the real bug at "hint 2 of
	// 2", never seeing rung 1 for it. A kind already seen never restarts it, so a
	// check whose failure alternates between two kinds (a hang and a panic, by
	// timing) keeps climbing to the reveal; within one kind the marker stays
	// monotonic, as above, and a run with no recorded evidence never restarts it.
	// An older binary ignores the field and keeps the plain monotonic marker.
	RungKinds map[string][]string `json:"hint_rung_kinds_seen,omitempty"`
	// "course/stage" -> the check ids that FAILED in the most recent graded run,
	// in verdict order. What a bare `sboot hint <stage>` targets (the first one),
	// and how it can tell "everything passes" from "never graded". Only written
	// once a stage has ids to say something about, so the e2e stub grader (no
	// check ids) still creates no state file.
	LastFailed map[string][]string `json:"last_failed,omitempty"`
	// "course/stage" -> the ids in LastFailed that the run's task listing read as
	// NOT STARTED (`absent`: the task's test does not exist yet), in the same
	// order. LastFailed keeps them, so a bare `sboot hint` can still point at the
	// current task; this is what lets the hint call such a row what it is rather
	// than "your failing check" (2026-10-03 review round PL-11 / D-LINUX-10,
	// ledger G467). Append-only like every field here: an older binary does not
	// see it, and a run with nothing absent deletes the entry.
	Absent map[string][]string `json:"last_absent,omitempty"`
	// "course/stage" -> the ids in LastFailed that the run's task listing lists as
	// WHOLE-LAB rows while tasks remain (grader/tasks.go TaskListing.Lab: `task =
	// "lab"`, printed "waits for every task"), in the same order. A not-started
	// hint offers the rows that ran and failed, and a whole-lab row is waiting on
	// the tasks, not a failure the learner can act on (2026-11-19, sprint 12 #198,
	// D-12, G2851: kernel-in-rust lab 04's `df.on.ist` was offered as "failed in
	// your last run" over the starter). Written and deleted like Absent.
	WholeLab map[string][]string `json:"last_whole_lab,omitempty"`
	// "course/stage" -> what the most recent graded run's `not yet implemented`
	// panic named (the text after "not yet implemented: ", "" when it named
	// nothing), read out of ANY row's evidence, an absent row's included —
	// recordListed drops an absent row's own evidence, and a run that stops at a
	// stub reads every row of the task absent (kernel-in-rust lab 04 at state 03:
	// `panic: kernel/src/gdt.rs:32: not yet implemented: lab 04 tasks 2–4 — …`).
	// The held footer of a not-started hint says the run stopped there and names
	// the task (2026-11-20, sprint 12 #198 for #182's (c), G2875). Absent: the run
	// printed no such panic. The learner's own kernel's words, never the rubric's.
	StubPanic map[string]string `json:"last_stub_panic,omitempty"`
	// "course/stage" -> whether the most recent graded run's transcript did NOT
	// arrive: true when the run's LBX_GATE record is `nothing-arrived` (B160, from
	// 0.25.0; any wording of the engine's sentence), or when any row's evidence,
	// an absent row's included, is one of the
	// engine's sentences for a run in which nothing from the course's tests
	// arrived (hint.go nothingArrived): the no-nonce-line sentence (noTranscriptMark,
	// grader/nonce.go nonceGate), and since G4312 the empty capture's "your kernel
	// never ran" (grader/guidance.go's L21 gate, which the nonce gate never speaks
	// over; 0.24.0 served it the no-output entry) and a kernel that never reached
	// its entry point; false otherwise. Written on every graded run with ids. Read
	// out of ANY row's evidence for the reason StubPanic is: recordListed drops
	// an absent row's own evidence, and a row the engine lists `absent` while it
	// FAILS (a serial, fb, vga or static partner row; G2845) left "every failing
	// row absent" standing for "nothing on the wire" when the transcript had
	// arrived — kernel-in-rust lab 02's line-ending row at 5/6 was answered with
	// `serial.no_output` (2026-12-15, QA branch validation of ee30a18b0, BVL13-1,
	// G4299; this field G4300). Missing for a stage: the run was recorded by a
	// CLI before the field, and the hint keeps that CLI's reading.
	NoTranscript map[string]bool `json:"last_no_transcript,omitempty"`
	// "course/stage" -> the most recent graded run, when it COUNTED NOTHING although the
	// kernel printed something (hint.go countedNothing: every failing row carries one
	// engine run-gate sentence — the nonce's or the trail's — and no row passed; B115,
	// 2026-12-15, G4313): that sentence, as `sboot test` printed it, and the current
	// task's rows. Deleted by the next graded run that does not count nothing, which
	// first puts back the rungs climbed under it (countedNothingRun.Before). A bare
	// `sboot hint` answers with the sentence and opens no hint; a named one climbs the
	// row's ladder under "your last run counted nothing"; bare `sboot` says "counted
	// nothing". An older binary ignores it and drops it on its next save, and this one
	// then reads the stage as it did before the field.
	CountedNothing map[string]*countedNothingRun `json:"last_counted_nothing,omitempty"`
	// "course/stage/check-id" -> the LAYER 0 observation the most recent graded
	// run produced for a check that FAILED — the learner's own evidence, verbatim
	// as the engine generated it (grader/guidance.go Observe).
	//
	// THE EVIDENCE BRIDGE (the failure-guidance spec "EVIDENCE-SELECTED"). `sboot
	// test` writes, `sboot hint` reads — the same one-way channel as LastFailed,
	// and for the same reason: hint runs long after the capture is gone, and
	// re-deriving what happened would be a second opinion about it. hint matches
	// an authored rung's selectors against this text so the ladder's last line can
	// name the cause THIS run points at instead of listing all four.
	//
	// Never rendered raw: only authored text is ever printed from a match, so a
	// course that authors no selectors is unaffected by anything stored here.
	// Cleared the moment the check passes, exactly like Fails.
	Evidence map[string]string `json:"last_evidence,omitempty"`
	// "course/stage" -> why the most recent LOCAL run produced no verdict at all:
	// "build" (the course's build command ran and failed), "toolchain:<tool>"
	// (it never started) or "engine" (the grading engine refused the lab and
	// exited >= 2 — G238; or no place for temporary files, G7992). NOT a score and never rendered as one — the L2a rule
	// stands — it exists so `sboot hint` can answer a learner whose build is
	// broken instead of telling them to run the test they just ran (dogfood
	// F00-5). Cleared by the next run that actually grades something.
	RunError map[string]string `json:"last_run_error,omitempty"`
	// "course/stage" -> true when that run was a build whose tool said a DOWNLOAD
	// failed (buildlog.go downloadFailedMarker; sprint 23 #348). Recorded by the run,
	// because BuildOut cannot be searched for the marker: it merges stdout with stderr
	// and drops the middle. RunError stays "build", the word every released binary
	// knows; an older one drops this field on its next save and hints as it always did.
	DownloadFailed map[string]bool `json:"last_download_failed,omitempty"`
	// "course/stage" -> what the BUILD printed when it produced no verdict: head
	// and tail, bounded, colour stripped (buildlog.go, maxBuildOutBytes).
	//
	// The evidence channel a failed build never had. Until 2026-09-02 the build
	// streamed to the terminal and nowhere else, so a run that died before any
	// check ran left the CLI knowing only THAT it failed — and on three fresh
	// machines the first thing a learner met was linker output the whole ladder
	// was blind to. Written by the same runs that write RunError and cleared with
	// it, so it can never outlive the failure it describes.
	//
	// Never echoed back verbatim: `sboot hint` matches signatures against it and
	// prints ITS OWN authored answer (toolchain.go). The learner has already read
	// the real text — it was on their screen.
	//
	// SECOND MEANING, from sboot 0.25.0 (B330): when RunError is "engine", the refusal's
	// lines that name a Cargo.toml in a folder of hers, never the root one (grade.go
	// manifestLines), else nothing.
	BuildOut map[string]string `json:"last_build_output,omitempty"`
	// "course/stage" -> how deep `sboot hint` has gone into the BUILD-FAILURE ladder
	// (buildhint.go, 2026-09-13), and for WHICH first compiler error.
	//
	// The check ladder's marker (Rungs) is keyed on a check id and never resets,
	// because a check's authored text is the same text however often the check
	// fails. A build failure has no check id, and its ladder is chosen by the
	// compiler's first error — so the marker carries a fingerprint of that error
	// (code, message, file; deliberately NOT the line, which moves whenever the
	// learner edits above it) and a different first error restarts at the top.
	// Only a fingerprint is stored, never the compiler's text: BuildOut above
	// already holds that, and is cleared with the failure it describes.
	BuildHints map[string]*buildHintMark `json:"build_hints,omitempty"`
	// "course/stage/check-id" -> how deep `sboot hint` has gone into the STUB-STATE
	// ladder for a check whose last run stopped at a `todo!()` (stubhint.go,
	// 2026-10-19, G1173), and for which FILE's `todo!()` (the sig; never the line).
	//
	// Its own counter, apart from Rungs, because the stub ladder is not the check's
	// ladder: while a body is unwritten the check's own rungs are not spent, and
	// unlike Rungs this one RESETS — recordListed drops it the moment a graded run's
	// evidence for that check carries no `todo!()` panic (the panic is gone). Only
	// the file is stored, never the evidence.
	StubHints map[string]*buildHintMark `json:"stub_hints,omitempty"`
	// course -> the stage of the most recent LOCAL run that produced no verdict at
	// all, cleared by the next run in that course that grades anything.
	//
	// It answers ONE question a bare `sboot hint` must ask before the account
	// frontier: is this learner's last run a build that died? A fully-verified
	// account whose build had just failed was told "all live labs are verified —
	// nothing to hint. Nice work" (D-WIN-4), which is the frontier's honest answer
	// to a question nobody asked; that learner is exactly the one lab 00's "new
	// machine, months from now" promise creates.
	Blocked map[string]string `json:"last_blocked_stage,omitempty"`
	// course id -> what the SERVER said about this course the last time we could
	// ask it (ux-plan §5/§7.5, the v0.4 orientation release). This is the offline
	// half of "server truth when online, cache offline": bare `sboot` and the
	// stage-defaulting commands read it when the platform is unreachable, and
	// every successful GET /api/v1/completions refreshes it. Append-only like
	// every other field here — stateVersion stays 1.
	Sync map[string]*courseSync `json:"course_sync,omitempty"`
	// "course/stage" -> the last LOCAL practice score ("3/5"), written by every
	// graded run. Purely presentational (the ▸ row's "last practice 3/5"), so
	// losing it costs one dash in the status screen and nothing else.
	LastScore map[string]string `json:"last_score,omitempty"`
	// course -> the stage of the most recent LOCAL graded run that did NOT pass
	// in full, cleared when that same stage later passes in full.
	//
	// The second question a bare `sboot hint` and a bare `sboot test` ask before
	// the account (D-MACOS-5 / D-WIN-6, 2026-09-13; for `test` below the frontier
	// since sboot-v0.24.0, G2612 — and dropped by the sync that first shows its
	// lab verified, forgetRunsVerifiedSince):
	// Blocked above covers a run with no verdict; this covers a run that graded
	// red on a lab the account already holds verified — the returning learner
	// re-proving lab 05 on a new machine — who was told "all live labs are
	// verified — nothing to hint" by a frontier that never saw the 8/14.
	LastRed map[string]string `json:"last_red_stage,omitempty"`
	// The course catalog as of the last successful GET /api/v1/courses, so
	// `sboot courses` and the out-of-repo status degrade to cached orientation
	// rather than a wall (P7).
	Catalog *catalogCache `json:"catalog,omitempty"`
	// nudge key ("repo/<course>") -> the UTC day it was last printed, "YYYY-MM-DD".
	//
	// The cadence half of P-21 (2026-09-02): a learner whose workspace has no
	// GitHub remote is told so after every PASSING submit — the moment there is
	// something worth showing — but at most ONCE A DAY on `sboot test`, which runs
	// dozens of times an hour and is the loop the nudge must stay out of. A day is
	// the coarsest unit that still catches someone who only works weekends.
	//
	// Append-only like every other field here, so stateVersion stays 1: an older
	// binary reading this file simply does not see the map, and nudges as it
	// always did.
	Nudged map[string]string `json:"nudged_on,omitempty"`

	// Workspaces is where each course's work was last seen on this machine — the
	// folder and the GitHub remote (credentials stripped) — so a returning learner
	// is told where their code is (resume.go, dogfood D3, 2026-10-06). Additive
	// and omitempty: an older binary ignores it on load.
	Workspaces map[string]*workspaceRecord `json:"workspaces,omitempty"`
	// Where this was loaded from. Unexported, so never serialized.
	path string
	// Whether record() actually changed anything. Nothing to record means nothing
	// to write: a learner whose checks all pass (and every run of the E2E, which
	// drives a stub grader emitting no check ids) should not have a state file
	// created for it at all.
	dirty bool
}

// countedNothingRun is one stage's CountedNothing record.
type countedNothingRun struct {
	// The engine's run-gate sentence, the row's whole Layer 0, bounded by
	// boundCountedNothing.
	Text string `json:"text"`
	// The rows a named `sboot hint <stage> <check>` is offered for: the listing's
	// current task's rows, in the failing set's order; every failing row on the flat
	// path (no listing: a lab with no task list, or a run under `--checks`), or when
	// the current task owns none of them.
	Rows []string `json:"rows,omitempty"`
	// Task is true when Rows are the current task's, so the bare answer says "this
	// task's checks", and "this lab's checks" otherwise (B119 Q4, G4687). A record
	// without it says "this lab's checks".
	Task bool `json:"task,omitempty"`
	// The serial log the run left (<run>/build/serial.log), as serialLogStamp names
	// it, or "" when the run left none. The log is one per COURSE, rewritten by the
	// next run of any of its labs, so a bare `sboot hint` points at it only while the
	// file is still this one (countedNothingLog). Added after debcbc846's review
	// (2026-12-15): lab 02 counted nothing, lab 03 ran, and the hint named the log as
	// lab 02's run while it held lab 03's. A record without it names no log.
	Log string `json:"log,omitempty"`
	// Row id -> where its ladder stood (Rungs, RungKinds) before its first climb while
	// this record stood (bumpRung), whether a named ask climbed it under "your last run
	// counted nothing" or after a build that failed since (nothing counted then either).
	// The next run that COUNTS puts each row back exactly there (setCountedNothing),
	// pass or fail; a build that fails restores nothing, and a second run that counts
	// nothing carries the map into its record, so the value is the one from before the
	// first climb. Rungs climbed while nothing counted are not spent; a rung a real
	// failure earned before the record is the value restored, so it stays spent (B115
	// O1, option B, 2026-12-15, G4314: after the panic was fixed, the first real failure
	// of a row climbed under the record answered "You've seen every written hint", the
	// symptom G2852 stops). An older binary drops the whole record on its next save,
	// and the rungs then stay spent, as 0.24.0 left them.
	Before map[string]*rungMark `json:"rungs_before,omitempty"`
}

// rungMark is one row's ladder as it stood: its rung and the failure kinds seen.
type rungMark struct {
	Rung  int      `json:"rung,omitempty"`
	Kinds []string `json:"kinds,omitempty"`
}

// serialLogStamp identifies a serial log by its content: "sha256:" and the hex digest
// of its bytes, or "" when it cannot be read. The content, not the modification time,
// because the sentence the bare hint prints is about what the file HOLDS, and a time
// is only as fine as the file system that keeps it (2 s on FAT, 100 ns on NTFS, the
// Windows side's on a WSL2 drvfs mount) and repeats after a clock is set back; a
// digest is the same on every OS the CLI runs on. Two runs never leave the same bytes
// on a gated lab (each prints its own `# sboot nonce`), and if two ever did, the file
// would still hold exactly what that run printed. One read of the log, which the
// engine bounds with the capture, at the record and at the bare hint.
func serialLogStamp(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return "sha256:" + sha256hex(b)
}

// maxCountedNothingBytes bounds the stored sentence. Every run-gate sentence the engine
// writes is under 400 bytes but one: the wrong-nonce sentence quotes the learner's own
// session line, which has no bound. A longer text keeps its first and last bytes around
// " … " (boundCountedNothing), so the engine's words at both ends survive and only the
// middle of the learner's quoted line is cut; the run still reads as one that counted
// nothing. Below the evidence store's 2048 (maxEvidenceBytes) on purpose: the bare hint
// prints it whole.
const maxCountedNothingBytes = 1024

// countedNothingTailBytes is how much of a cut text's end boundCountedNothing keeps:
// more than the longest tail any run-gate sentence carries after its variable part.
const countedNothingTailBytes = 320

// boundCountedNothing is s, or, over maxCountedNothingBytes, its head and its last
// countedNothingTailBytes joined by " … ", cut on rune boundaries, within the bound.
func boundCountedNothing(s string) string {
	if len(s) <= maxCountedNothingBytes {
		return s
	}
	const mark = " … "
	h := maxCountedNothingBytes - countedNothingTailBytes - len(mark)
	for h > 0 && !utf8.RuneStart(s[h]) {
		h--
	}
	t := len(s) - countedNothingTailBytes
	for t < len(s) && !utf8.RuneStart(s[t]) {
		t++
	}
	// Nor inside a `\u{1b}` escape the engine wrote in the learner's quoted line (at most
	// 10 bytes): the head ends before it, the tail starts after it, so both only shrink.
	if i := strings.LastIndexByte(s[:h], '\\'); i >= 0 && h-i < 10 && strings.HasPrefix(s[i:], `\u{`) && !strings.Contains(s[i:h], "}") {
		h = i
	}
	if i := strings.LastIndexByte(s[:t], '\\'); i >= 0 && t-i < 10 && strings.HasPrefix(s[i:], `\u{`) && !strings.Contains(s[i:t], "}") {
		if j := strings.IndexByte(s[t:], '}'); j >= 0 {
			t += j + 1
		}
	}
	return s[:h] + mark + s[t:]
}

// courseSync is one course's server-derived progress, cached for offline
// orientation ("as of last sync").
type courseSync struct {
	// stage id -> the official score ("4/4"; may be "" when the server did not
	// say). Presence in the map is what means "verified".
	Verified map[string]string `json:"verified"`
	// stage id -> the latest PRACTICE score the server has seen for a stage not
	// yet verified — what makes "last practice 3/5" true on a fresh machine,
	// where the local LastScore has never been written.
	Practice map[string]string `json:"practice,omitempty"`
	// The most recent stage a PRACTICE run touched, per the server's attempt
	// list — what lets the out-of-repo course rows say "lab 02 in progress".
	LastAttempt string `json:"last_attempt,omitempty"`
	// RFC3339. When this course was last synced from the server.
	SyncedAt string `json:"synced_at,omitempty"`
	// The account the server answered for (2026-10-03, PL-1). What mergeSync keys
	// on: a stage verified for one account is never carried into another's view
	// on a machine where both have signed in. "" for a cache written before this
	// field, by `sboot start`'s seed, or with no handle in the answer — and such
	// a cache is replaced, never merged.
	Handle string `json:"handle,omitempty"`
	// stage id -> the newest PASSED official grade on a stage not yet verified:
	// submitted, not yet Completed (2026-10-16, sprint 3 #31, ledger G972). What
	// turns bare `sboot`'s `next:` from `sboot submit` into Complete on the lab
	// page, the only writer of a completion. Filled from the completions answer's
	// appended `passed_submissions` (server truth), and by `sboot submit`'s own
	// pass on this machine (markSubmitted), so the very next screen is right even
	// offline. Append-only and omitempty, like every field here: an older binary
	// ignores it.
	Submitted map[string]*submittedGrade `json:"submitted,omitempty"`
	// Whether the answer this was built from SAID which stages have a passed
	// submission: false for a platform from before #31, which sends no
	// `passed_submissions` key (unknown, not none). Never serialized.
	submittedKnown bool
}

// submittedGrade is one passed, not-yet-Completed official grade.
type submittedGrade struct {
	Score string `json:"score,omitempty"` // "16/16"; "" when the maximum is unknown
	URL   string `json:"url,omitempty"`   // the submission's Code Review page, where Complete lives
}

// catalogCache is the course catalog as of the last successful fetch.
type catalogCache struct {
	Courses  []catalogCourse `json:"courses"`
	SyncedAt string          `json:"synced_at,omitempty"`
}

// stateDir resolves the config directory. SBOOT_STATE_DIR overrides it (tests and
// the guidance verification script use that rather than touching a real home).
func stateDir() (string, error) {
	if d := os.Getenv("SBOOT_STATE_DIR"); d != "" {
		return d, nil
	}
	if runtime.GOOS == "windows" {
		d, err := os.UserConfigDir() // %AppData%
		if err != nil {
			return "", err
		}
		return filepath.Join(d, "sboot"), nil
	}
	// XDG on every unix, including macOS: the failure-guidance spec names
	// ~/.config/sboot explicitly, and `sboot config` (M3) will share this file.
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "sboot"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "sboot"), nil
}

// loadState never fails the caller: guidance is a nicety, and a corrupt or
// unreadable state file must not stop someone grading their kernel. The cost of a
// reset is one lost escalation.
func loadState() *guidanceState {
	s := &guidanceState{
		Version:      stateVersion,
		Fails:        map[string]int{},
		Rungs:        map[string]int{},
		RungKinds:    map[string][]string{},
		Evidence:     map[string]string{},
		LastFailed:   map[string][]string{},
		Absent:       map[string][]string{},
		WholeLab:     map[string][]string{},
		StubPanic:    map[string]string{},
		NoTranscript: map[string]bool{},
		RunError:     map[string]string{},
		BuildOut:     map[string]string{},
		BuildHints:   map[string]*buildHintMark{},
		StubHints:    map[string]*buildHintMark{},
		Blocked:      map[string]string{},
		Sync:         map[string]*courseSync{},
		LastScore:    map[string]string{},
		LastRed:      map[string]string{},
		Nudged:       map[string]string{},
	}
	s.CountedNothing = map[string]*countedNothingRun{}
	s.DownloadFailed = map[string]bool{}
	dir, err := stateDir()
	if err != nil {
		return s
	}
	s.path = filepath.Join(dir, "state.json")
	b, err := os.ReadFile(s.path)
	if err != nil {
		return s
	}
	var loaded guidanceState
	if err := json.Unmarshal(b, &loaded); err != nil || loaded.Version != stateVersion {
		return s
	}
	if loaded.Fails != nil {
		s.Fails = loaded.Fails
	}
	if loaded.Rungs != nil {
		s.Rungs = loaded.Rungs
	}
	if loaded.RungKinds != nil {
		s.RungKinds = loaded.RungKinds
	}
	if loaded.Evidence != nil {
		s.Evidence = loaded.Evidence
	}
	if loaded.LastFailed != nil {
		s.LastFailed = loaded.LastFailed
	}
	if loaded.Absent != nil {
		s.Absent = loaded.Absent
	}
	if loaded.StubPanic != nil {
		s.StubPanic = loaded.StubPanic
	}
	if loaded.WholeLab != nil {
		s.WholeLab = loaded.WholeLab
	}
	if loaded.NoTranscript != nil {
		s.NoTranscript = loaded.NoTranscript
	}
	if loaded.CountedNothing != nil {
		s.CountedNothing = loaded.CountedNothing
	}
	if loaded.RunError != nil {
		s.RunError = loaded.RunError
	}
	if loaded.DownloadFailed != nil {
		s.DownloadFailed = loaded.DownloadFailed
	}
	if loaded.BuildOut != nil {
		s.BuildOut = loaded.BuildOut
	}
	if loaded.BuildHints != nil {
		s.BuildHints = loaded.BuildHints
	}
	if loaded.StubHints != nil {
		s.StubHints = loaded.StubHints
	}
	if loaded.Blocked != nil {
		s.Blocked = loaded.Blocked
	}
	if loaded.Sync != nil {
		s.Sync = loaded.Sync
	}
	if loaded.LastScore != nil {
		s.LastScore = loaded.LastScore
	}
	if loaded.LastRed != nil {
		s.LastRed = loaded.LastRed
	}
	if loaded.Nudged != nil {
		s.Nudged = loaded.Nudged
	}
	s.Workspaces = loaded.Workspaces
	s.Catalog = loaded.Catalog
	s.upgradeRules(loaded.RulesVersion)
	return s
}

// upgradeRules repairs, once, a file written under older rules (rulesVersion),
// and marks it dirty so the next save writes the marker.
//
// To 1 (sboot-v0.24.0, G2706): every red on a lab this file's cache holds verified
// is dropped. Before 0.24.0 such a red was skipped at READ time below the frontier
// (`!isVerified(red)` in resolveGradedStage), so nothing ever forgot it — and the
// file cannot say whether it was a re-test or a run the account verified past since.
// Read by 0.24.0's rule, the cache "knew" the lab, so the red would count as a
// deliberate re-test (forgetRunsVerifiedSince) and bare `test`/`hint` would grade
// it until a full-marks run. Dropping it is the pre-0.24.0 answer — the account's
// current lab (at the frontier, where the old CLI did follow it, the frontier's
// own answer) — and costs at most one re-test red, which the next red run puts
// back. A blocked run is left alone: it was always the very last run, and the old
// CLI already followed it on a verified lab for `hint` (hintStage) and for `test`
// at the frontier — but NOT for bare `test` below the frontier, which 0.23 answered
// with the current lab. So a build that died on lab N, N verified elsewhere and a
// pre-0.24 sync on this machine recording it, has 0.24's first bare `test` grade N
// once (the cache "knew" N); the next run that grades anything clears it. That one
// stale grade is the cost accepted: dropping blocked runs here would send bare
// `hint` away from a genuine re-prove build failure (D-WIN-4).
func (s *guidanceState) upgradeRules(from int) {
	if from >= rulesVersion {
		return
	}
	if from < 1 {
		for course, stage := range s.LastRed {
			if s.isVerified(course, stage) {
				delete(s.LastRed, course)
			}
		}
	}
	s.dirty = true
}

// nudgeDue reports whether a once-a-day nudge has not been printed today.
//
// UTC, not local time: the only thing this must not do is fire twice in one
// sitting, and a learner whose clock crosses midnight mid-session is a better
// outcome than one whose timezone change re-arms it.
func (s *guidanceState) nudgeDue(key string) bool {
	return s.Nudged[key] != utcDay()
}

func (s *guidanceState) markNudged(key string) {
	if s.Nudged == nil {
		s.Nudged = map[string]string{}
	}
	if s.Nudged[key] == utcDay() {
		return
	}
	s.Nudged[key] = utcDay()
	s.dirty = true
}

func utcDay() string { return time.Now().UTC().Format("2006-01-02") }

// save writes the state atomically (temp file + rename) so an interrupted run
// cannot leave a truncated file that resets everyone's counters.
func (s *guidanceState) save() error {
	if s.path == "" || !s.dirty {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	s.Version = stateVersion
	s.RulesVersion = rulesVersion
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func stateKey(course, stage, checkID string) string {
	return course + "/" + stage + "/" + checkID
}

// tierSpec is the `id=N,...` ladder spec (grade.go `tierCaps` reads it): the checks
// in this stage that consecutive failures have already escalated. Returns "" when
// nobody has earned anything, which is the common case.
//
// A check with p prior consecutive failures is on attempt p+1 now, so Layer 2 is
// earned once p+1 >= l2Threshold.
func (s *guidanceState) tierSpec(course, stage string) string {
	prefix := stateKey(course, stage, "")
	var specs []string
	for k, n := range s.Fails {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if n+1 >= l2Threshold {
			specs = append(specs, strings.TrimPrefix(k, prefix)+"=2")
		}
	}
	// Deterministic order: the argument shows up in SBOOT_DEBUG output and in the
	// guidance verification script, and an unstable one is miserable to assert on.
	sort.Strings(specs)
	return strings.Join(specs, ",")
}

// record folds this run's verdict into the counters: a failure increments, a pass
// clears. Checks without an id (an older lab.toml) are skipped — they still get
// Layers 0 and 1, they just cannot escalate, which is why every check in our
// content carries one.
//
// It also records the run's FAILING SET in order, for `sboot hint` — but only
// once the stage has id-carrying checks and something to say: a first run where
// everything passes writes nothing, preserving "an all-green learner (and the
// e2e stub grader) gets no state file at all".
//
// THE TASK LIST'S TWO CORRECTIONS (docs/lab-page-v2.md §4, 2026-09-30), applied
// only when the engine wrote a listing (`tasks` non-nil):
//
//	· a check the run marked `absent` — its test does not exist yet, because the
//	  task is not started — is neither a failure nor a pass: its counter is left
//	  where it was, so a task begun on the fourth run meets Layer 1 on its first
//	  real failure instead of Layer 2 (the counter used to climb on every run);
//	· the failing set is written CURRENT TASK FIRST, so a bare `sboot hint`
//	  (hint.go defaultHintTarget, "the first failing check") points at the task
//	  the learner is on rather than at the first failing row in rubric order.
func (s *guidanceState) record(course, stage string, checks []localCheck) {
	s.recordListed(course, stage, checks, nil)
}

// recordListed is record with the run's task listing (nil for the flat path). It
// reports whether the run was recorded: false when it carried no check (a build that
// failed, a refusal), which leaves every per-lab record as it was.
func (s *guidanceState) recordListed(course, stage string, checks []localCheck, tasks *taskListing) bool {
	var failing, absent []string
	haveIDs := false
	panicked, named := "", false
	noTranscript := false
	for _, c := range checks {
		if !named && c.id != "" {
			panicked, named = stubPanicNamed(c.evidence)
		}
		// The engine's LBX_GATE record says so first (B160: `nothing-arrived`, the run with
		// no session line); the sentences are the fallback for an engine from before the
		// record, and the only reading for the runs no record carries (observeCheck's
		// empty capture and entry-point sentences). Reading the record keeps a reworded
		// no-session-line sentence from turning this run into "not started" (fix round
		// 1 of #333, review 1's must-fix 2).
		if c.id != "" && (nothingArrived(c.evidence) || (c.gated && c.gate == gateRecordNothingArrived)) {
			noTranscript = true
		}
	}
	for _, c := range checks {
		if c.id == "" {
			continue
		}
		haveIDs = true
		k := stateKey(course, stage, c.id)
		if tasks != nil && tasks.States[c.id] == "absent" {
			// Not tried, so not failed — and whatever an earlier real failure left
			// as this row's evidence is not this run's: a later `sboot hint` must
			// not quote it as if it were.
			failing = append(failing, c.id)
			absent = append(absent, c.id)
			if _, had := s.Evidence[k]; had {
				delete(s.Evidence, k)
				s.dirty = true
			}
			s.clearStubHint(k)
			continue
		}
		if c.pass {
			if _, had := s.Fails[k]; had {
				delete(s.Fails, k)
				s.dirty = true
			}
			if _, had := s.Evidence[k]; had {
				delete(s.Evidence, k)
				s.dirty = true
			}
		} else {
			failing = append(failing, c.id)
			s.Fails[k]++
			s.dirty = true
			s.setEvidence(k, c.evidence)
		}
		// The stub ladder belongs to the `todo!()` it climbed (G1173): a run whose
		// evidence for this check carries none — it passed, or it now fails on its
		// merits — ends it, so the same stub met again later starts at the top.
		if _, stubbed := classifyStub(s.Evidence[k]); !stubbed || c.pass {
			s.clearStubHint(k)
		}
	}
	if !haveIDs {
		return false
	}
	lk := course + "/" + stage
	_, had := s.LastFailed[lk]
	// A first run that passes is recorded too, as the explicit empty list below:
	// it used to leave no trace, so `sboot hint` right after it told the learner
	// to run the `sboot test` they had just run (ledger G631, RFB-A-2).
	s.setAbsent(lk, absent)
	// Only while tasks remain: once every task is done the list prints a failing
	// whole-lab row in full, as the failure it then is.
	var wholeLab []string
	if tasks != nil && tasks.Current > 0 {
		for _, id := range failing {
			if containsString(tasks.Lab, id) {
				wholeLab = append(wholeLab, id)
			}
		}
	}
	s.setIDs(s.WholeLab, lk, wholeLab)
	s.setStubPanic(lk, panicked, named)
	if was, had := s.NoTranscript[lk]; !had || was != noTranscript {
		s.NoTranscript[lk] = noTranscript
		s.dirty = true
	}
	if tasks != nil && tasks.Current > 0 {
		failing = currentTaskFirst(failing, tasks)
	}
	s.setCountedNothing(lk, countedNothing(checks), failing, tasks)
	if had && sameStrings(s.LastFailed[lk], failing) {
		return true
	}
	if failing == nil {
		failing = []string{} // an EXPLICIT empty list means "graded, all passing"
	}
	s.LastFailed[lk] = failing
	s.dirty = true
	return true
}

// currentTaskFirst reorders a failing set so the current task's own rows lead it,
// the rest keeping their rubric order behind them.
func currentTaskFirst(failing []string, tasks *taskListing) []string {
	own := currentTaskRows(tasks)
	// Within the head, a row that RAN and failed leads a row whose test does not
	// exist yet: a bare `sboot hint` then answers the failure with its evidence
	// rather than the unwritten test with a generic rung.
	var head, headAbsent, tail []string
	for _, id := range failing {
		switch {
		case own[id] && tasks.States[id] == "absent":
			headAbsent = append(headAbsent, id)
		case own[id]:
			head = append(head, id)
		default:
			tail = append(tail, id)
		}
	}
	return append(append(head, headAbsent...), tail...)
}

// setCountedNothing records (text != "") or drops one stage's CountedNothing: the
// sentence, bounded, and the rows a named hint is offered for — the current task's
// failing rows when the run PRINTED the task list, every failing row on the flat
// path. A run that printed the flat list (`--checks`, `sboot submit`) still carries
// the listing (taskListing.flat), and its rows are the lab's: the learner was shown
// no task to call them "this task's" (fix round 1 of #333, G4687).
func (s *guidanceState) setCountedNothing(key, text string, failing []string, tasks *taskListing) {
	old := s.CountedNothing[key]
	if text == "" {
		if _, had := s.CountedNothing[key]; had {
			s.restoreRungs(key, old)
			delete(s.CountedNothing, key)
			s.dirty = true
		}
		return
	}
	rows, task := failing, false
	if tasks != nil && tasks.Current > 0 && !tasks.flat {
		own := currentTaskRows(tasks)
		var mine []string
		for _, id := range failing {
			if own[id] {
				mine = append(mine, id)
			}
		}
		if len(mine) > 0 {
			rows, task = mine, true
		}
	}
	run := &countedNothingRun{Text: boundCountedNothing(text), Rows: append([]string(nil), rows...), Task: task}
	if old != nil && old.Text == run.Text && sameStrings(old.Rows, run.Rows) && old.Task == run.Task {
		return
	}
	if old != nil {
		// Still nothing has counted since the first climb: its "before" is the one kept.
		run.Before = old.Before
	}
	s.CountedNothing[key] = run
	s.dirty = true
}

// restoreRungs puts every row climbed while cn stood back where its ladder stood
// before its first climb (countedNothingRun.Before). Called only when a run COUNTS.
func (s *guidanceState) restoreRungs(key string, cn *countedNothingRun) {
	if cn == nil {
		return
	}
	for id, m := range cn.Before {
		if m == nil {
			continue
		}
		k := key + "/" + id
		if m.Rung > 0 {
			s.Rungs[k] = m.Rung
		} else {
			delete(s.Rungs, k)
		}
		if len(m.Kinds) > 0 {
			s.RungKinds[k] = append([]string(nil), m.Kinds...)
		} else {
			delete(s.RungKinds, k)
		}
	}
}

// recordRun is recordListed for a run the engine graded in `run`, the CLI's run dir
// (`sboot test`, `sboot submit`): after the record, a run that counted nothing is
// stamped with the serial log the engine just left there (serialLogStamp), so the
// bare hint can tell that file from the next run's.
//
// ONLY THE RUN THAT WAS RECORDED STAMPS (G4688, sboot-v0.25.0). A run with no check
// (a build that failed, a refusal) records nothing, so the record is still the
// earlier run's, and the log is not that run's: it was stamped over with whatever
// the course's log then held, the next lab's run's included.
func (s *guidanceState) recordRun(course, stage, run string, checks []localCheck, tasks *taskListing) {
	if !s.recordListed(course, stage, checks, tasks) {
		return
	}
	cn := s.CountedNothing[course+"/"+stage]
	if cn == nil {
		return
	}
	if stamp := serialLogStamp(serialLogPath(run)); cn.Log != stamp {
		cn.Log = stamp
		s.dirty = true
	}
}

// serialLogPath is where the engine saves a run's whole serial under the run dir
// (grader/cmd/sboot-judge seriallog.go serialLogPath).
func serialLogPath(run string) string {
	return filepath.Join(run, "build", "serial.log")
}

// countedNothingLog is the serial log a bare `sboot hint` points at after a run that
// counted nothing, spelled as `sboot test` printed it, or "" — the run left none, or
// the file is no longer the one it left (another run of the course has written it
// since, or removed it).
func countedNothingLog(run string, cn *countedNothingRun) string {
	p := serialLogPath(run)
	if cn.Log == "" || serialLogStamp(p) != cn.Log {
		return ""
	}
	return runSerialLog(run)
}

// countedNothingRun is the stage's CountedNothing record, or nil: none, or the stage's
// last local run produced no verdict (a build that failed since speaks first, and the
// record is about the run before it).
func (s *guidanceState) countedNothingRun(course, stage string) *countedNothingRun {
	if s.lastRunError(course, stage) != "" {
		return nil
	}
	return s.CountedNothing[course+"/"+stage]
}

// currentTaskRows is the set of rows the listing's current task owns — a `:::done
// with M` task's are its partner's, the ones the terminal printed as its evidence.
func currentTaskRows(tasks *taskListing) map[string]bool {
	own := map[string]bool{}
	for _, t := range tasks.Tasks {
		if t.N != tasks.Current {
			continue
		}
		rows := t.Checks
		if t.With != nil {
			// A `:::done with M` task's rows are its partner's — the ones the
			// terminal just printed as its evidence.
			for _, p := range tasks.Tasks {
				if p.N == *t.With {
					rows = p.Checks
				}
			}
		}
		for _, id := range rows {
			own[id] = true
		}
	}
	return own
}

// maxEvidenceBytes bounds one check's stored observation. The engine already
// bounds a quoted failure block (grader/cmdrun.go evidenceMaxBytes), so this is
// the belt to that braces: a course whose Layer 0 is generated some other way
// still cannot grow this file without limit. Cutting it can only cost a selector
// match, which falls back to the static rung.
const maxEvidenceBytes = 2048

// setEvidence records one failing check's observation, or drops the row when the
// run produced none (an engine older than the guidance field — the ladder then
// renders exactly as it did before this existed).
func (s *guidanceState) setEvidence(key, text string) {
	if len(text) > maxEvidenceBytes {
		text = text[:maxEvidenceBytes]
	}
	if text == "" {
		if _, had := s.Evidence[key]; had {
			delete(s.Evidence, key)
			s.dirty = true
		}
		return
	}
	if s.Evidence[key] == text {
		return
	}
	s.Evidence[key] = text
	s.dirty = true
}

// evidence is what the most recent graded run observed about this check, or ""
// when there is nothing recorded — never graded, passing, or an old engine.
func (s *guidanceState) evidence(course, stage, checkID string) string {
	return s.Evidence[stateKey(course, stage, checkID)]
}

// lastFailed answers `sboot hint`'s two questions at once: which checks failed
// last time (in verdict order), and whether this stage has ever been graded at
// all — nil-with-false meaning "run `sboot test` first".
func (s *guidanceState) lastFailed(course, stage string) ([]string, bool) {
	f, ok := s.LastFailed[course+"/"+stage]
	return f, ok
}

// setAbsent records which of a stage's failing rows the last run read as not
// started, deleting the entry when none were (so a flat verdict, or a run with
// every row tried, leaves nothing behind).
func (s *guidanceState) setAbsent(key string, ids []string) {
	s.setIDs(s.Absent, key, ids)
}

// setIDs writes one stage's id list into a per-stage map (Absent, WholeLab),
// deleting the entry when the list is empty.
func (s *guidanceState) setIDs(m map[string][]string, key string, ids []string) {
	if len(ids) == 0 {
		if _, had := m[key]; had {
			delete(m, key)
			s.dirty = true
		}
		return
	}
	if sameStrings(m[key], ids) {
		return
	}
	m[key] = ids
	s.dirty = true
}

// setStubPanic records (named) or drops one stage's StubPanic.
func (s *guidanceState) setStubPanic(key, text string, named bool) {
	if !named {
		if _, had := s.StubPanic[key]; had {
			delete(s.StubPanic, key)
			s.dirty = true
		}
		return
	}
	if old, had := s.StubPanic[key]; had && old == text {
		return
	}
	s.StubPanic[key] = text
	s.dirty = true
}

// transcriptMissing reports whether the last graded run of this stage had nothing
// on the wire: its transcript never arrived, so no row of it says anything about
// its own code (noCheckTarget). The run's own record (NoTranscript) decides; a run
// recorded by a CLI before that field keeps the reading it had then — every
// failing row absent, or the nonce gate's sentence as the bare hint's target's
// evidence on the flat path.
func (s *guidanceState) transcriptMissing(course, stage string, failing []string) bool {
	if missing, known := s.NoTranscript[course+"/"+stage]; known {
		return missing
	}
	return allNotStarted(s, course, stage, failing) ||
		strings.Contains(s.evidence(course, stage, defaultHintTarget(failing)), noTranscriptMark)
}

// stubPanic reports whether the last graded run of this stage stopped at a
// `not yet implemented` panic, and what that panic named.
func (s *guidanceState) stubPanic(course, stage string) (string, bool) {
	t, ok := s.StubPanic[course+"/"+stage]
	return t, ok
}

// stubPanicRe finds Rust's `todo!()`/`unimplemented!()` panic message in a row's
// evidence, as the run printed it: `not yet implemented`, then `: <what it
// names>` when the stub was given a message. The message ends at the line's end,
// or at the `"` the engine closes a quoted serial line with. What the run
// PRINTED decides it, never the course or its language.
var stubPanicRe = regexp.MustCompile(`not yet implemented(?::[ \t]*([^"\r\n]*))?`)

// maxStubPanicRunes bounds the named task as the footer quotes it.
const maxStubPanicRunes = 160

// stubPanicNamed is what a row's evidence says a `not yet implemented` panic
// named: (text, true) when the panic is there — text "" when it named nothing —
// and ("", false) when it is not. The text is the learner's own kernel's output,
// so it is cleaned before it is ever printed: control characters dropped, the
// trailing full stop the engine's sentence adds trimmed, and the length bounded.
func stubPanicNamed(evidence string) (string, bool) {
	m := stubPanicRe.FindStringSubmatch(evidence)
	if m == nil {
		return "", false
	}
	var b strings.Builder
	n := 0
	for _, r := range m[1] {
		if unicode.IsControl(r) {
			continue
		}
		if n == maxStubPanicRunes {
			b.WriteString("…")
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimRight(strings.TrimSpace(b.String()), "."), true
}

// wholeLab reports whether the last listed run of this stage listed the check as a
// whole-lab row (WholeLab).
func (s *guidanceState) wholeLab(course, stage, checkID string) bool {
	return containsString(s.WholeLab[course+"/"+stage], checkID)
}

// notStarted reports whether the last graded run of this stage read the check as
// not started — its test did not exist yet — rather than as failing.
func (s *guidanceState) notStarted(course, stage, checkID string) bool {
	return containsString(s.Absent[course+"/"+stage], checkID)
}

// hasLocalWork reports whether ANY local trace of working this stage exists on
// this machine: a graded run (LastFailed/LastScore), a run that failed to grade
// (RunError), or ladder history (Fails/Rungs). The R1-7 signal (round-1
// dogfood, 2026-08-25): a defaulted `sboot submit` that lands on a stage with
// NO local work is very likely a learner who meant the lab they just finished —
// bare submit moved to the next lab the moment the previous one completed — so
// the gate refusal names both interpretations instead of suggesting `--force`
// on untouched starter code.
func (s *guidanceState) hasLocalWork(course, stage string) bool {
	lk := course + "/" + stage
	if _, ok := s.LastFailed[lk]; ok {
		return true
	}
	if _, ok := s.LastScore[lk]; ok {
		return true
	}
	if _, ok := s.RunError[lk]; ok {
		return true
	}
	prefix := stateKey(course, stage, "")
	for k := range s.Fails {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	for k := range s.Rungs {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

// noteRunError folds a run that produced NO verdict into the state, and clears the
// note the moment one does. Called by both local paths (`sboot test` and submit's
// gate), because either can be the last thing the learner ran.
//
// It writes no score and touches no ladder counter: a run that never graded is not
// evidence of being stuck, only of being blocked.
func (s *guidanceState) noteRunError(course, stage string, res graderRun) {
	switch {
	case res.launchFailed && errors.As(res.launchErr, new(*tempFolderError)):
		// Nothing to install: `sboot hint` answers "engine" with "it printed why, and what to do
		// next", which is so here too (G7174, G7992).
		s.setRunError(course, stage, "engine")
		s.setBuildOut(course, stage, "")
		s.clearBuildHint(course, stage)
		s.setBlocked(course, stage)
	case res.launchFailed:
		reason := "toolchain"
		if tool := missingTool(res.launchErr); tool != "" {
			reason += ":" + tool
		}
		s.setRunError(course, stage, reason)
		s.setBuildOut(course, stage, res.buildOut)
		s.setBlocked(course, stage)
	case res.buildFailed:
		s.setRunError(course, stage, "build")
		s.setBuildOut(course, stage, res.buildOut)
		s.setBlocked(course, stage)
	case res.cargoRejected:
		// The engine refused at resolve and said, by its record, that cargo rejected
		// the learner's Cargo.toml, so the build could not have run (G4098). That is the
		// learner's build, and `sboot hint` answers it with the build ladder over
		// cargo's lines, as a compile error. Every other refusal stays "engine" (G238).
		s.setRunError(course, stage, "build")
		s.setBuildOut(course, stage, res.buildOut)
		s.setBlocked(course, stage)
	case res.engineRefused:
		// The engine refused the lab (G238). BEFORE wave 2 this fell through the
		// switch, so the note kept the reason of an OLDER run and `sboot hint`
		// answered a build failure the learner had already fixed. The build's own
		// output is cleared with it: a refusal at resolve time means the build
		// never ran, and a refusal at grade time means it succeeded — either way
		// the last build log is not evidence about this run, and leaving it would
		// let the linker classifier fire on text from a different failure.
		//
		// Since B330 the same key holds, for a refusal, its lines that name a Cargo.toml in a
		// folder of hers, and nothing for any other; `sboot hint` asks only whether there are any.
		s.setRunError(course, stage, "engine")
		s.setBuildOut(course, stage, res.refusedManifests)
		s.clearBuildHint(course, stage)
		s.setBlocked(course, stage)
	case res.graded():
		s.clearRunError(course, stage)
		s.setBuildOut(course, stage, "")
		// The build ladder's position belongs to the failure it climbed (G282): a
		// run that graded ended that failure, so the same error met again later is
		// a new stall and starts at the top.
		s.clearBuildHint(course, stage)
		s.clearBlocked(course)
	default:
		return // this run changed no reason, so what is recorded beside it stands
	}
	s.setDownloadFailed(course, stage, res.downloadFailed)
}

// setDownloadFailed records or drops one stage's DownloadFailed.
func (s *guidanceState) setDownloadFailed(course, stage string, failed bool) {
	k := course + "/" + stage
	if s.DownloadFailed[k] == failed {
		return
	}
	if failed {
		s.DownloadFailed[k] = true
	} else {
		delete(s.DownloadFailed, k)
	}
	s.dirty = true
}

// downloadFailed reports whether the run lastRunError speaks of stopped at a failed
// download.
func (s *guidanceState) downloadFailed(course, stage string) bool {
	return s.DownloadFailed[course+"/"+stage]
}

// maxBuildOutBytes bounds one blocked run's recorded build output. buildlog.go
// already bounds what it collects; this is the belt to that braces, and it is the
// number that keeps state.json small enough to rewrite on every run.
const maxBuildOutBytes = 16 << 10

// setBuildOut records (or drops, on "") what the build printed for one stage.
func (s *guidanceState) setBuildOut(course, stage, text string) {
	k := course + "/" + stage
	if len(text) > maxBuildOutBytes {
		text = text[:maxBuildOutBytes]
	}
	if text == "" {
		if _, had := s.BuildOut[k]; had {
			delete(s.BuildOut, k)
			s.dirty = true
		}
		return
	}
	if s.BuildOut[k] == text {
		return
	}
	s.BuildOut[k] = text
	s.dirty = true
}

// buildOut is what the build printed on the last run of this stage that produced
// no verdict, or "" — never graded, graded since, or an older state file.
func (s *guidanceState) buildOut(course, stage string) string {
	return s.BuildOut[course+"/"+stage]
}

// setBlocked remembers WHICH stage the last non-grading run of this course was.
func (s *guidanceState) setBlocked(course, stage string) {
	if s.Blocked[course] == stage {
		return
	}
	s.Blocked[course] = stage
	s.dirty = true
}

// clearBlocked is called by every run that grades: once anything in this course
// has real checks to talk about, the ladder's normal rules apply again.
func (s *guidanceState) clearBlocked(course string) {
	if _, had := s.Blocked[course]; !had {
		return
	}
	delete(s.Blocked, course)
	s.dirty = true
}

// blockedStage is the stage a bare `sboot hint` should answer before it consults
// the account frontier, or "" when the last local run in this course graded.
func (s *guidanceState) blockedStage(course string) string {
	return s.Blocked[course]
}

func (s *guidanceState) setRunError(course, stage, reason string) {
	k := course + "/" + stage
	if s.RunError[k] == reason {
		return
	}
	s.RunError[k] = reason
	s.dirty = true
}

// clearRunError marks the state dirty only when it actually deleted something, so
// a learner whose every run grades cleanly still gets no state file written.
func (s *guidanceState) clearRunError(course, stage string) {
	k := course + "/" + stage
	if _, had := s.RunError[k]; !had {
		return
	}
	delete(s.RunError, k)
	s.dirty = true
}

// lastRunError is the reason the most recent local run produced no verdict, or "".
func (s *guidanceState) lastRunError(course, stage string) string {
	return s.RunError[course+"/"+stage]
}

// recordScore keeps the last local practice score for the status screen's
// "last practice 3/5". Never recorded as 0/0 — a run with no verdict produced no
// score to keep (the L2a rule, which `sboot test` now applies to the practice
// record and the terminal as well: graderRun.graded).
func (s *guidanceState) recordScore(course, stage string, score, max int) {
	if max <= 0 {
		return
	}
	s.setLastRed(course, stage, score < max)
	v := fmt.Sprintf("%d/%d", score, max)
	k := course + "/" + stage
	if s.LastScore[k] == v {
		return
	}
	s.LastScore[k] = v
	s.dirty = true
}

// setLastRed records a graded run's colour for the course: a red run makes its
// stage the one bare `test` and `hint` answer; a full-marks run on ANY stage ends
// the claim (sboot-v0.24.0, #157's review). The rule `sboot help` states is "the
// lab your last run on this machine did not pass": once the last run passed, there
// is no such lab. Before 0.24.0 a full-marks run on a different stage left the red
// — harmless while only bare hint read it, wrong once bare test follows it too
// (red on 06, then 04 passes in full: bare test graded 06, not the current 05).
func (s *guidanceState) setLastRed(course, stage string, red bool) {
	switch {
	case red:
		if s.LastRed[course] == stage {
			return
		}
		s.LastRed[course] = stage
	default:
		if _, had := s.LastRed[course]; !had {
			return
		}
		delete(s.LastRed, course)
	}
	s.dirty = true
}

// lastRedStage is the stage of this course's most recent local red run, or "".
func (s *guidanceState) lastRedStage(course string) string {
	return s.LastRed[course]
}

// unfinishedRun is the lab of this machine's last run in the course that did not
// pass: one that produced no verdict (Blocked) first, else one that graded below
// full marks (LastRed), else "". What bare `sboot test` and `sboot hint` answer
// ahead of the account's current lab (main.go resolveGradedStage, sboot-v0.24.0).
func (s *guidanceState) unfinishedRun(course string) string {
	if b := s.Blocked[course]; b != "" {
		return b
	}
	return s.LastRed[course]
}

// forgetRunsVerifiedSince drops this course's unfinished run — the blocked stage,
// the red stage, each on its own — when the answer being merged shows that lab
// verified and the cache it replaces did not, for the same account: the account
// verified it AFTER the run (a fix that went up from another machine, or through
// the web), so the run no longer says where the learner is (the 2026-09-23
// skeptic's stale red; G351, G464). A run on a lab this machine already knew was
// verified is a deliberate re-test, and stays (D-LINUX-2, G2611/G2612).
//
// When the old cache cannot say — none, the `sboot start` seed, another account —
// a verified lab drops the run: the pre-0.24.0 answer, and the safe one, since it
// falls back to the account's current lab. No timestamp is stored: the ORDER of
// two facts this file already keeps is the whole signal.
func (s *guidanceState) forgetRunsVerifiedSince(course string, old, fresh *courseSync, handle string) {
	knew := func(stage string) bool {
		if old == nil || old.Handle == "" || old.Handle != handle {
			return false
		}
		_, ok := old.Verified[stage]
		return ok
	}
	for _, m := range []map[string]string{s.Blocked, s.LastRed} {
		stage := m[course]
		if stage == "" {
			continue
		}
		if _, now := fresh.Verified[stage]; now && !knew(stage) {
			delete(m, course)
			s.dirty = true
		}
	}
}

// isVerified reports whether the cached server progress holds this stage verified.
func (s *guidanceState) isVerified(course, stage string) bool {
	if cs := s.Sync[course]; cs != nil {
		_, ok := cs.Verified[stage]
		return ok
	}
	return false
}

// labPassed reports whether this machine's cached progress holds a server pass on this
// stage: submitted, or Completed. What it does not know reads as not passed.
func (s *guidanceState) labPassed(course, stage string) bool {
	if cs := s.Sync[course]; cs != nil && cs.Submitted[stage] != nil {
		return true
	}
	return s.isVerified(course, stage)
}

// setSync replaces one course's cached server progress after a successful fetch.
func (s *guidanceState) setSync(course string, sync *courseSync) {
	s.Sync[course] = sync
	s.dirty = true
}

// mergeSync is setSync for a server answer: VERIFIED NEVER SHRINKS (2026-10-03,
// review round PL-1 = D-LINUX-1/D-WIN-2, ledger G463).
//
// A completed lab stays completed forever (CLAUDE.md, "Access, pricing"), yet the
// sync rebuilt Verified from scratch out of the newest 200 attempts the server
// returned — so once 200 practice runs buried a lab's one verified row, the next
// sync un-verified it: 7 of 7 became 0 of 7, the next lab drew locked, bare `sboot
// test`/`sboot hint` went back to lab 00, and `sboot courses` (one all-course
// window) let practice in one course erase another's. The server now answers every
// verified row whatever the window (G461), and this is the CLI's own half for a
// platform that does not: every stage the cache already held verified is kept.
//
// Two answers are believed outright, and they are why this is not a blind union:
//   - a DIFFERENT ACCOUNT (or a cache with no account on it): the cache describes
//     someone else's progress, or cannot say whose;
//   - an answer with NO ROWS for the course: the window can bury a row only under
//     newer ones, so an empty answer is the server saying the progress is gone — a
//     reset (scripts/reset-learner.mjs, the canary between rounds) or a deletion.
//
// Returns the course's progress as stored, which is what the caller should render.
func (s *guidanceState) mergeSync(course string, fresh *courseSync, handle string, serverHasRows bool) *courseSync {
	fresh.Handle = handle
	old := s.Sync[course]
	if old != nil && serverHasRows && handle != "" && old.Handle == handle {
		for stage, score := range old.Verified {
			if _, have := fresh.Verified[stage]; have {
				continue
			}
			if fresh.Verified == nil {
				fresh.Verified = map[string]string{}
			}
			fresh.Verified[stage] = score
			delete(fresh.Practice, stage)
		}
		// SUBMITTED IS NOT VERIFIED: it shrinks. An answer that carries
		// `passed_submissions` is the whole truth and replaces the map (a reset
		// deletes the submissions, and the list comes back empty). Only an answer
		// WITHOUT the key — a platform from before #31 — keeps what this machine
		// knew, so a new CLI against an older platform does not wipe its own
		// submit's record and send the learner back to `sboot submit` (G997).
		if !fresh.submittedKnown && len(old.Submitted) > 0 {
			fresh.Submitted = map[string]*submittedGrade{}
			for stage, g := range old.Submitted {
				fresh.Submitted[stage] = g
			}
		}
	}
	for stage := range fresh.Verified { // a Completed lab is past Complete
		delete(fresh.Submitted, stage)
	}
	s.forgetRunsVerifiedSince(course, old, fresh, handle)
	s.setSync(course, fresh)
	return fresh
}

// markSubmitted records a passing official grade that is not yet Completed — called
// by `sboot submit` on every pass, so the next bare `sboot` (offline
// included) names Complete instead of the submit that just ran (G994). The next
// online answer that carries `passed_submissions` replaces it.
func (s *guidanceState) markSubmitted(course, stage, score, url string) {
	cs := s.Sync[course]
	if cs == nil {
		cs = &courseSync{Verified: map[string]string{}}
		s.Sync[course] = cs
	}
	if cs.Submitted == nil {
		cs.Submitted = map[string]*submittedGrade{}
	}
	cs.Submitted[stage] = &submittedGrade{Score: score, URL: url}
	s.dirty = true
}

// setCatalog replaces the cached catalog after a successful fetch.
func (s *guidanceState) setCatalog(c *catalogCache) {
	s.Catalog = c
	s.dirty = true
}

// bumpRung climbs one rung of the hint ladder for a check and returns the rung
// just earned (1-based). Monotonic (see the Rungs field), except that a kind of
// failure this check has not shown before starts it again, once (RungKinds,
// D-LINUX-6). While the lab's last run counted nothing, the first climb of a row
// first notes where its ladder stood, so the next run that counts can put it back
// (countedNothingRun.Before, G4314).
func (s *guidanceState) bumpRung(course, stage, checkID string) int {
	k := stateKey(course, stage, checkID)
	if cn := s.CountedNothing[course+"/"+stage]; cn != nil {
		if _, noted := cn.Before[checkID]; !noted {
			if cn.Before == nil {
				cn.Before = map[string]*rungMark{}
			}
			cn.Before[checkID] = &rungMark{Rung: s.Rungs[k], Kinds: append([]string(nil), s.RungKinds[k]...)}
		}
	}
	if kind := failureKind(s.evidence(course, stage, checkID)); kind != "" && !containsString(s.RungKinds[k], kind) {
		if len(s.RungKinds[k]) > 0 {
			s.Rungs[k] = 0
		}
		s.RungKinds[k] = append(s.RungKinds[k], kind)
	}
	s.Rungs[k]++
	s.dirty = true
	return s.Rungs[k]
}

// peekRung is the rung an ask that spends nothing serves: the highest rung this
// check has revealed, or rung 1 on a check that has revealed none (D-13 (a): a
// not-started row, G2852). It never writes the marker.
func (s *guidanceState) peekRung(course, stage, checkID string) int {
	if r := s.Rungs[stateKey(course, stage, checkID)]; r > 0 {
		return r
	}
	return 1
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// debugf reports state trouble only under SBOOT_DEBUG. A learner does not need to
// hear about our bookkeeping mid-lab.
func debugf(format string, args ...any) {
	if os.Getenv("SBOOT_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "sboot: "+format+"\n", args...)
	}
}
