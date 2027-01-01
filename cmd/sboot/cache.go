// OUR half of the old workspace: the course's tests (`labs/<stage>/lab.toml`) and its
// build tooling, cached in the sboot data directory and never in the learner's git
// repo (the workspace-split design "Resolved (2026-07-26)").
//
//	~/.local/share/sboot/courses/<course>/
//	├── current                  ← one line: the active spec version
//	├── ran                      ← the last two labs run here (see tidyCourse)
//	├── <spec-version>/          ← one spec; each part is placed whole, or replaced by a whole one
//	│   ├── spec.json              the manifest this version was built from
//	│   ├── LICENSE                all rights reserved — NOT the repo's MIT.
//	│   │                          Always present; see engineMarker.
//	│   ├── xtask/                 the course's BUILD tooling, if it has any
//	│   ├── .cargo/ + rust-toolchain.toml   likewise (Rust courses only)
//	│   ├── bin/                   the engine; placed/, see ownFiles; earlier/<stage>, see
//	│   │                          earlierLab; named/<stage>, see nameExtras
//	│   └── labs/<stage>/          the tests, one lab at a time: lab.toml and its checks/
//	└── work/                    ← scratch; every binary skips it when it lists versions
//	    ├── <repo-key>/            a build root, one per repo (see stageRun)
//	    └── fetch-<pid>-<random>/  a download being unpacked (see partialDir)
//
// THE GRADER IS IN HERE, as `bin/sboot-judge` — a compiled binary fetched per
// platform, digest-checked and exec'd, and NOT part of this program (it is not
// published with the MIT CLI; see the grading-engine distribution decision). What else is cached is
// a course's own build tooling and its tests — so a C course caches a LICENCE, some
// TOML and the engine, and needs no Rust anywhere.
//
// It has been three things in a month, which is why every comment about it is dated:
// a Rust crate in the learner's repo (`xtask/`), then code compiled into this binary
// (Phase 4 of the Rust→Go port, 2026-08-02), then this. The middle one lasted hours —
// it made publishing the CLI mean publishing the engine under an irreversible licence.
//
// macOS uses ~/Library/Application Support/sboot, Windows %LOCALAPPDATA%\sboot.
// SBOOT_CACHE_DIR overrides all of it (tests use that rather than a real home).
//
// ── WHY THE DIRECTORY IS VERSIONED ──────────────────────────────────────────────
// Because that is what makes a refresh safe: fetch alongside, flip a pointer, and only
// then let the old copy go. A stale spec is a *different directory*, never an overwritten
// one, so a learner whose connection drops keeps a working grader. The old copy goes at the
// end of a run the platform answered (tidyCourse), with the labs she is done with. The version
// is a content hash of the build tooling plus every
// lab's whole tree, computed by scripts/build-workspace-template.sh — equality is all the
// staleness rule needs (the CLI release policy §6).
//
// ── WHY FETCHING IS PER LAB ──────────────────────────────────────────────────────
// A lab's tests arrive when the learner reaches that lab, so tests for labs they have
// not reached never touch their disk. content-protection.md ranks unpublished future
// stages above hidden rubrics by leak damage, and no licence achieves that — only the
// structure does. One thing keeps that from blocking work at a lab
// boundary: every online command brings the lab the learner is on when it is missing (bringLab;
// never one she has not reached). Nothing
// downloads a course ahead: `sboot fetch` did, and is gone (2026-12-22, G5182).
//
// ── A LAB THAT IS HERE RUNS WITHOUT THE NETWORK ─────────────────────────────────
// No page promises offline work since 2026-12-22, and a dropped connection, or our own site
// down, still must not stop someone in the middle of a lab. So every network call in this file FAILS OPEN. If the platform
// cannot be reached and a usable spec is already cached, we grade with it and say
// nothing louder than a debug line. `SBOOT_OFFLINE=1` skips the network entirely.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// specManifest is GET /api/v1/courses/:id/spec. Fields are append-only, like every
// other /api/v1 shape: an older binary must keep working against a newer manifest.
type specManifest struct {
	Course  string `json:"course"`
	Title   string `json:"title"`
	Version string `json:"version"`
	// The minimum `sboot` this spec needs, or "". ENFORCED since 2026-08-02 — see
	// minCLIRefusal, and the CLI release policy §6 ("old binary + new spec refuses
	// THAT LAB by name"). It was carried-but-inert for a month before that, in the
	// wire shape from day one, so turning it on needed no manifest change and no
	// server deploy — which is the only reason it could be switched on in the same
	// commit as the change that made it load-bearing.
	MinCLI string `json:"min_cli"`
	// The learner's source directory name, or "" for the historical default "os"
	// (repo.go, defaultTree). Added 2026-08-18 so a course whose subject is not an
	// operating system stops shipping a top-level `os/`. Absent from every manifest
	// written before then, and unknown to every binary released before then — which
	// is why the empty value has to mean "os" rather than being an error, and why
	// `sboot start` only writes the sboot.toml line when it differs from the default.
	Tree string `json:"tree"`
	// The slug of the thing this course builds — `word-game`, `kernel`,
	// `sqlite-reader` (course.yaml `artifact`, 2026-09-02). From 2026-09-02 to
	// 2026-10-07 it named the folder `sboot start` unpacks into and the repo `sboot
	// repo` creates (`<artifact>-sb`); since then both are `sourceboot-<course>`
	// (workspaceName) and this CLI no longer reads it. The field stays because the
	// manifest is append-only and released binaries still read it.
	//
	// Absent from an older platform's manifest and from every course that has not
	// been named, so the empty value is not an error.
	Artifact string `json:"artifact"`
	// The course's BUILD TOOLING bundle (`xtask/` and cargo config for a Rust
	// course; nothing but the LICENCE for a Makefile one). Named `engine` for the
	// oldest of reasons — it used to hold the Rust grader — and kept because
	// /api/v1 shapes are append-only.
	Engine struct {
		Digest string `json:"digest"`
	} `json:"engine"`
	// The GRADING ENGINE, which is a compiled binary and therefore per platform.
	// Added 2026-08-02; absent from an older platform's manifest, which is exactly
	// what judgeRelease reports as "this course publishes no engine for you".
	Judge specJudge `json:"judge"`
	// How this course is BUILT and where its artifact lands — course.yaml's
	// `grader:` block, served by the platform's getGrader. The CLI runs the build
	// itself and passes the artifact path to the engine; it once hardcoded
	// `cargo xtask grade`, which is exactly why a C or Zig course could not have used
	// the same CLI (docs/multi-language-options.md).
	//
	// Deliberately NOT part of the spec version's content hash: it is configuration
	// rather than content, and renaming a build command must not invalidate every
	// learner's cached tests. It rides on the manifest response next to `title` for
	// the same reason.
	Grader specGrader `json:"grader"`
	Labs   []specLab  `json:"labs"`
	Err    string     `json:"error"`
	// Set only on a 410: this course id was RETIRED, and this is what it became
	// (platform lib/api-gate.ts renamedResponse). Append-only like every other
	// field here — an older platform never sends it, and "" means "not a rename",
	// which is exactly the behaviour this binary had before the field existed.
	RenamedTo string `json:"renamed_to"`
	// Which plan lock a 403 of the whole course is (heardCourse).
	Lock string `json:"lock,omitempty"`
	// How this course runs on Windows when that is not natively: "wsl2" or ""
	// (course.yaml `windows`, sprint 8 #112). Spread by the platform only when
	// set, so "" is every other course AND every older platform — native, which
	// refuses nothing (wsl2.go). Rides the manifest so `sboot test` knows it with
	// no extra request, and offline from the spec.json materialise writes.
	Windows string `json:"windows,omitempty"`
	// What `sboot run` says about a lab of this course that has no `run` key
	// (course.yaml `run.refusal`, sprint 12 #188, sboot-v0.25.0). Server-worded
	// (the CLI release policy §0's wording rule); `{stage}` is replaced by the lab.
	// Absent from every course with no run block and from every older platform,
	// where runRefusal falls back to the binary's own line.
	RunRefusal string `json:"run_refusal,omitempty"`
	// What `sboot debug` runs for this course when it is not kernel-in-rust's
	// `cargo xtask debug` (course.yaml `run.debug`, sprint 19 #293): a value whose
	// first word is engineToken, `sboot-judge debug` (run.go bootThroughEngine).
	// Absent from every other course and every older platform, where runDebug runs
	// `cargo xtask debug` as it always has; a value that does not name the engine is
	// ignored the same way (scripts/lib/run-key.sh refuses one at build time).
	Debug string `json:"debug,omitempty"`
}

// specGrader mirrors the platform's `Grader` interface (platform/lib/content.ts).
// Only Build and Artifact are read here; the two judge commands are server-side
// overrides and are carried so a cached spec.json round-trips whole.
type specGrader struct {
	Build        string `json:"build"`
	Judge        string `json:"judge"`
	JudgeCapture string `json:"judgeCapture"`
	Artifact     string `json:"artifact"`
	// The capture shape ("boot" | "cmd", 2026-08-13). Carried for round-trip
	// fidelity like the judge overrides: the ENGINE decides how to capture from
	// the rubric's own `[[run]]` block, so the CLI reads nothing from this — a
	// cmd-capture lab simply never boots, and Artifact goes unused.
	Capture string `json:"capture"`
}

// specJudge is the grading engine's release, keyed by "<goos>-<goarch>".
//
// A MAP RATHER THAN A LIST, and the key is the same tuple the User-Agent already
// carries, so the CLI asks for a name it computes from its own build constants and
// never has to interpret a list it may not understand.
type specJudge struct {
	Platforms map[string]specJudgeBinary `json:"platforms"`
}

// specJudgeBinary is what a learner is about to EXECUTE, so it carries the digest
// that has to match before it may (fetchJudge, judgeBinary).
type specJudgeBinary struct {
	Digest string `json:"digest"`
	Bytes  int    `json:"bytes"`
}

type specLab struct {
	Stage  string `json:"stage"`
	Digest string `json:"digest"`
	Bytes  int    `json:"bytes"`
	Live   bool   `json:"live"`
	// The human title (ux-plan §7.3, additive): what the status rows and the
	// `grading <stage> — "<title>"` header render. Absent from an older
	// platform's manifest, and every consumer falls back to the stage id.
	Title string `json:"title"`
	// The command `sboot run` executes in the run dir for this lab, split on
	// spaces like grader.build (course.yaml `run.labs`, sprint 12 #188,
	// sboot-v0.25.0; docs/sboot-run-2026-11-17.md Option 2 B). The command is the
	// course's, in the engine bundle, so a fix to how a lab boots is data, not a
	// CLI release. "" = nothing to run: the refusal above.
	Run string `json:"run,omitempty"`
}

func (m *specManifest) lab(stage string) *specLab {
	for i := range m.Labs {
		if m.Labs[i].Stage == stage {
			return &m.Labs[i]
		}
	}
	return nil
}

// spec is a materialised spec version on disk: where it is and what it is.
type spec struct {
	course  string
	version string
	dir     string // <cache>/courses/<course>/<version>
}

// engineMarker is the one file EVERY build-tooling bundle carries, whatever the
// course: scripts/build-workspace-template.sh always writes it. See hasTooling.
const engineMarker = "LICENSE"

// judgeDir / judgeName: where the compiled grading engine lands, and what it is
// called. `bin/` rather than the spec root so that stageRun can skip it by name and
// not copy 3 MB into every repo's staging dir (the engine is exec'd where it lies).
const judgeDir = "bin"
const judgeName = "sboot-judge"

// hasTooling reports whether the course's BUILD TOOLING bundle has been extracted
// here. Keys on the LICENCE, which is the one file every such bundle carries
// whatever the course: scripts/build-workspace-template.sh always writes it.
//
// It used to key on `xtask/`, which stopped being universal on 2026-08-02 — kernel-in-c
// builds with a Makefile in the learner's own `os/`, so its tooling bundle is the
// LICENCE and nothing else. Keying on xtask/ would have made that course
// permanently "not cached": every command would refetch, every fetch would succeed,
// and cachedSpec would still say no.
func (s spec) hasTooling() bool {
	st, err := os.Stat(filepath.Join(s.dir, engineMarker))
	return err == nil && !st.IsDir()
}

// judgePath is the grading engine for THIS platform inside this spec version.
func (s spec) judgePath() string {
	return filepath.Join(s.dir, judgeDir, judgeName+exeSuffix())
}

// hasJudge reports whether the engine binary is here.
func (s spec) hasJudge() bool {
	st, err := os.Stat(s.judgePath())
	return err == nil && !st.IsDir()
}

// wholeTooling and wholeJudge hold what is here to the digests `m` publishes: a release before
// sboot-v0.25.0 could leave half of either in place (G5047). Presence is all there is to ask
// where the manifest publishes no digest.
func (s spec) wholeTooling(m *specManifest) bool {
	if !s.hasTooling() || m.Engine.Digest == "" {
		return s.hasTooling()
	}
	own, ok := s.toolingFiles(m)
	return ok && own.digest() == m.Engine.Digest
}

// toolingFiles is the tooling's own files, when they are whole (ownFiles).
func (s spec) toolingFiles(m *specManifest) (fileSums, bool) {
	return ownFiles(s.dir, s.placedPath(toolingList), m.Engine.Digest, notTooling)
}

func (s spec) wholeJudge(m *specManifest) bool {
	want := m.Judge.Platforms[platformKey()].Digest
	if !s.hasJudge() || want == "" {
		return s.hasJudge()
	}
	b, err := readPlain(s.judgePath())
	return err == nil && sha256hex(b) == want
}

// materialised reports whether this spec version can actually grade: the course's
// build tooling AND the engine that scores it.
//
// BOTH, since 2026-08-02, and the "both" is the point. The engine stopped being
// compiled into `sboot` and became a fetched binary, so a spec dir holding the
// tooling and no engine is a dir that looks cached and cannot produce a verdict.
// That is precisely the shape the grading-engine distribution decision §4 calls the one
// unacceptable outcome — a silent wrong number — so it is folded into the question
// every caller already asks.
func (s spec) materialised() bool { return s.hasTooling() && s.hasJudge() }

// exeSuffix is Windows' `.exe`, and nothing anywhere else.
func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// platformKey names the engine build this binary needs: the same `<goos>-<goarch>`
// tuple the User-Agent already reports, computed from THIS build's constants rather
// than read off anything, so it cannot be talked into fetching a foreign binary.
func platformKey() string { return runtime.GOOS + "-" + runtime.GOARCH }

// buildToolDir is the course's own build tooling, when it has any — `cargo xtask
// build` for the Rust courses, nothing at all for a Makefile course. NOT the grader:
// that is judgePath, a separate binary.
func (s spec) buildToolDir() string       { return filepath.Join(s.dir, "xtask") }
func (s spec) labsDir() string            { return filepath.Join(s.dir, "labs") }
func (s spec) labDir(stage string) string { return filepath.Join(s.labsDir(), stage) }

func (s spec) hasLab(stage string) bool {
	st, err := os.Stat(filepath.Join(s.labDir(stage), "lab.toml"))
	return err == nil && !st.IsDir()
}

// wholeLab reports whether the lab here may be graded with: every file of its own is there, as
// the manifest publishes it or as this program placed it (so a manifest whose digest is wrong
// costs nobody a lab that arrived whole). What is left is half a lab a release before
// sboot-v0.25.0 unpacked, or one changed since, and correct code can fail those tests (G5048).
// A file the lab does not own changes nothing, and is not staged (G5052, ownPaths). Presence is
// all there is to ask where no digest is published.
func (s spec) wholeLab(stage string) bool {
	_, ok := s.labFiles(stage)
	return ok
}

// labFiles is the lab's own files, when they are whole (ownFiles).
func (s spec) labFiles(stage string) (fileSums, bool) {
	if !s.hasLab(stage) {
		return nil, false
	}
	digest := ""
	if m := s.cachedManifest(); m != nil && len(m.Labs) > 0 {
		l := m.lab(stage)
		if l == nil {
			return nil, false // a folder of the learner's, not a lab of this version
		}
		digest = l.Digest
	}
	return ownFiles(s.labDir(stage), s.placedPath(stage), digest, nil)
}

// placedPath holds the list of the lab's files (ownFiles), or the tooling's. In bin/, which
// every released binary leaves out of a staging root, and which goes when its version is pruned.
func (s spec) placedPath(stage string) string {
	return filepath.Join(s.dir, judgeDir, "placed", stage)
}

// toolingList is the tooling's name in placed/, specList spec.json's; no stage begins with a dot.
const (
	toolingList = ".tooling"
	specList    = ".spec"
	engineList  = ".engine" // what came in bin/ with the grading engine
)

// notWhole says what is wrong with a lab that is here and not whole, by file, and what puts it
// right without a download.
func (s spec) notWhole(stage string) string {
	dir := s.labDir(stage)
	if own := readList(s.placedPath(stage)); own != nil {
		return fmt.Sprintf("  %s, in %s\n"+
			"  Nothing was graded. Put it back as it was and `sboot test %s` grades again", someOf(own.wrong(dir)), dir, stage)
	}
	// Placed by a release that kept no list: which file it is cannot be told.
	var names []string
	for _, p := range sumFiles(dir, nil).sorted() {
		if q := strconv.Quote(p); q != `"`+p+`"` {
			p = q
		}
		names = append(names, p)
	}
	return fmt.Sprintf("  A download was cut short, or a file was changed or added in %s\n"+
		"  It holds: %s\n"+
		"  Nothing was graded. If you added a file there, move it out and `sboot test %s` grades again", dir, someOf(names), stage)
}

func someOf(names []string) string {
	const most = 8
	if len(names) > most {
		names = append(names[:most:most], fmt.Sprintf("and %d more", len(names)-most))
	}
	return strings.Join(names, ", ")
}

// WHOSE FILE IT IS (G5052). `sboot where` prints these folders and the manual sends a learner
// there to read the tests, so an editor's swap file, a project folder or her own notes turn up
// among ours. Only our own files count, and only they are staged; hers stay where they are.
//
// The manifest cannot say which is which: it publishes one digest over a whole tree and names
// no file. So the list is kept here, when a lab or the tooling is placed, in bin/placed/. For
// one a release before sboot-v0.25.0 placed there is none, and it is found once: whatever part
// of the folder has the published digest IS the lab, however it was found.

// fileSums is a tree's files: slash path from its root, to sha256.
type fileSums map[string]string

// pathSet is a tree's files and the directories that hold them, by slash path. nil is
// everything.
type pathSet map[string]bool

func (p pathSet) has(rel string) bool { return p == nil || p[rel] }

func (p pathSet) add(under string, f fileSums) {
	for name := range f {
		for name = path.Join(under, name); name != "." && !p[name]; name = path.Dir(name) {
			p[name] = true
		}
	}
}

func (f fileSums) paths() pathSet {
	p := pathSet{}
	p.add("", f)
	return p
}

// sumFiles reads a tree. `skip`, when not nil, says which paths to leave out, a directory with
// all it holds. A file that cannot be read is left out: if it is one of ours it is missing.
func sumFiles(dir string, skip func(rel string) bool) fileSums {
	f := fileSums{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel != "." && skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if b, err := os.ReadFile(p); err == nil {
				f[rel] = sha256hex(b)
			}
		}
		return nil
	})
	return f
}

func (f fileSums) sorted() []string {
	out := make([]string, 0, len(f))
	for p := range f {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// rows and digest are the manifest's digest of a tree: over every file, by path and content
// (scripts/build-workspace-template.sh sha256_tree).
func (f fileSums) rows() string {
	rows := make([]string, 0, len(f))
	for p, sum := range f {
		rows = append(rows, "./"+p+" "+sum+"\n")
	}
	// By path, in byte order: no path is a prefix of another followed by a space.
	sort.Strings(rows)
	return strings.Join(rows, "")
}

func (f fileSums) digest() string { return sha256hex([]byte(f.rows())) }

// wrong names each of these files that `dir` lacks or holds changed.
func (f fileSums) wrong(dir string) []string {
	own := f.paths()
	have := sumFiles(dir, func(rel string) bool { return !own[rel] })
	var out []string
	for _, p := range f.sorted() {
		if have[p] == "" {
			out = append(out, p+" is missing")
		} else if have[p] != f[p] {
			out = append(out, p+" is changed")
		}
	}
	return out
}

func (f fileSums) without(drop func(p string) bool) fileSums {
	out := make(fileSums, len(f))
	for p, sum := range f {
		if !drop(p) {
			out[p] = sum
		}
	}
	return out
}

// matching is the part of `f` that has the published digest, or nil: all of it; without what
// editors and file managers leave (leftover); without one more file or folder, or two. A
// miss costs a download, never a wrong grade.
func (f fileSums) matching(published string) fileSums {
	if f.digest() == published {
		return f
	}
	rest := f.without(func(p string) bool {
		for _, name := range strings.Split(p, "/") {
			if leftover(name) {
				return true
			}
		}
		return false
	})
	if rest.digest() == published {
		return rest
	}
	var units []string
	for p := range rest.paths() {
		units = append(units, p)
	}
	// The shallowest first: a folder goes in one step.
	sort.Slice(units, func(i, j int) bool {
		if a, b := strings.Count(units[i], "/"), strings.Count(units[j], "/"); a != b {
			return a < b
		}
		return units[i] < units[j]
	})
	in := func(p, unit string) bool { return p == unit || strings.HasPrefix(p, unit+"/") }
	// So that a folder of thousands of files is not a wait: a published lab takes a tenth of it.
	budget := 200_000
	try := func(a, b string) fileSums {
		budget -= len(rest)
		if out := rest.without(func(p string) bool { return in(p, a) || in(p, b) }); out.digest() == published {
			return out
		}
		return nil
	}
	for _, a := range units {
		if out := try(a, a); out != nil || budget < 0 {
			return out
		}
	}
	for i, a := range units {
		for _, b := range units[i+1:] {
			if out := try(a, b); out != nil || budget < 0 {
				return out
			}
		}
	}
	return nil
}

// leftover names what an editor, a file manager or cargo leaves in a folder someone opened.
// No published lab or tooling has such a name (TestTreeDigestIsThePublishedOne).
func leftover(name string) bool {
	name = strings.ToLower(name)
	switch name {
	case ".idea", ".vscode", ".directory", ".localized", "icon\r", "target":
		return true
	}
	ext := path.Ext(name)
	return osFiles[name] || strings.HasPrefix(name, "._") || strings.HasPrefix(name, ".#") || strings.HasPrefix(name, "#") ||
		strings.HasSuffix(name, "~") || ext == ".bak" || ext == ".orig" || ext == ".tmp" || (len(ext) == 4 && strings.HasPrefix(ext, ".sw"))
}

// osFiles, in lower case: Finder's, and Explorer's two.
var osFiles = map[string]bool{".ds_store": true, "thumbs.db": true, "desktop.ini": true}

// readPlain is os.ReadFile of what is a file: a pipe in its place would be waited for without end.
func readPlain(p string) ([]byte, error) {
	if st, err := os.Stat(p); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, errors.New("it is not a file")
	}
	return os.ReadFile(p)
}

// ownFiles is the files of ours in `dir`, and whether every one is there unchanged: those the
// list names; without a list that holds, those the published digest is of, whose list is then
// written. Where no digest is published, all of them. `skip` names top-level entries that are
// not this tree's.
func ownFiles(dir, list, published string, skip map[string]bool) (fileSums, bool) {
	if own := readList(list); own != nil && len(own.wrong(dir)) == 0 {
		return own, true
	}
	all := sumFiles(dir, func(rel string) bool { return skip[rel] })
	if published == "" {
		return all, true
	}
	own := all.matching(published)
	if own == nil {
		return nil, false
	}
	writeList(list, own)
	return own, true
}

// writeSealed and readSealed: the digest of a text, then the text, so that one cut short, or one
// a learner changed or put there, is none. Best effort: without a list the published digest alone
// decides.
func writeSealed(file, text string) bool {
	return noteDir(filepath.Dir(file)) == nil && putFile(file, []byte(sha256hex([]byte(text))+"\n"+text), 0o644) == nil
}

func readSealed(file string) string {
	b, err := readPlain(file)
	if err != nil {
		return ""
	}
	digest, text, _ := strings.Cut(string(b), "\n")
	if text == "" || sha256hex([]byte(text)) != digest {
		return ""
	}
	return text
}

func writeList(list string, f fileSums) { writeSealed(list, f.rows()) }

// readList is the files on a list, or nil where there is none that holds.
func readList(list string) fileSums {
	f, _ := parseList(list)
	return f
}

// parseList tells a list with a row this program never writes, an error, from no list.
func parseList(list string) (fileSums, error) {
	text := readSealed(list)
	if text == "" {
		return nil, nil
	}
	f := fileSums{}
	for _, row := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		i := strings.LastIndex(row, " ")
		if i < 3 || row[:2] != "./" || len(row)-i-1 != 2*sha256.Size {
			return nil, errNotAPath(row)
		}
		f[row[2:i]] = row[i+1:]
	}
	return f, nil
}

func errNotAPath(name string) error {
	return fmt.Errorf("sboot's own list of these files is damaged: it names %q", name)
}

// ownPaths is every path of this version that is ours, from its directory: the tooling's and
// each whole lab's. It is what stageRun stages, so a file of the learner's reaches no build, no
// lint and no grade, and neither does a lab that may not be graded. nil, everything, for a
// cache with no manifest to ask.
func (s spec) ownPaths() pathSet {
	m := s.cachedManifest()
	if m == nil {
		return nil
	}
	own := pathSet{}
	tooling, ok := s.toolingFiles(m)
	if !ok {
		// Offline alone: online materialise has replaced it.
		if tooling = readList(s.placedPath(toolingList)); tooling == nil {
			tooling = sumFiles(s.dir, func(rel string) bool { return notTooling[rel] || leftover(path.Base(rel)) })
		}
	}
	own.add("", tooling)
	for _, stage := range s.labsPresent() {
		if lab, ok := s.labFiles(stage); ok {
			own.add("labs/"+stage, lab)
		}
	}
	return own
}

// A REPAIR DELETES NOTHING OF HERS (G5221). `fresh` is about to replace `old`. keepHers puts into
// it, before the replacement, so that there is no moment without them, what is in `old` and not
// ours: under its own name; or, where a file or folder of ours goes, under that name and ".yours",
// beside ours. A link in the way of ours is removed instead (dropLink). Ours is a file that is as it was placed (`was`), or as the download has it, or the
// beginning of that: a copy cut short. Linked where the disk can, so that an editor with one open
// goes on writing the same file. What cannot be carried over stops the repair before anything has
// changed (errInTheWay). `only`, when not nil, says which top-level entries are looked at.
func keepHers(old, fresh string, own, was fileSums, only map[string]bool) (moved [][2]string, err error) {
	ours := own.paths()
	var look func(dir string) error
	look = func(dir string) error {
		entries, err := os.ReadDir(filepath.Join(old, dir))
		if err != nil {
			return &errInTheWay{filepath.Join(old, dir), err}
		}
		for _, e := range entries {
			rel := path.Join(dir, e.Name())
			from, to := filepath.Join(old, rel), filepath.Join(fresh, rel)
			isFile := own[rel] != ""
			switch {
			case dir == "" && only != nil && !only[rel]:
				continue
			case ours[rel] && !isFile && e.IsDir():
				if err := look(rel); err != nil {
					return err
				}
				continue
			case isFile && e.Type().IsRegular() && ourCopy(from, to, was[rel]):
				continue
			}
			link := isLink(e.Type())
			if _, err := os.Lstat(to); err == nil {
				if link { // it goes, and nothing of what it leads to
					if err := dropLink(from); err != nil {
						return err
					}
					continue
				}
				name := freeName(rel, old, fresh)
				moved = append(moved, [2]string{rel, name})
				to = filepath.Join(fresh, name)
			}
			if err := copyTree(from, to); err != nil {
				return &errInTheWay{from, err}
			}
		}
		return nil
	}
	if st, err := os.Lstat(old); err != nil || !st.IsDir() {
		return nil, nil // nothing there, or not a folder: placeLab
	}
	return moved, look("")
}

type errInTheWay struct {
	path string
	err  error
}

func (e *errInTheWay) Error() string {
	return fmt.Sprintf("the course's files could not be put in place: sboot could not move what is at '%s' (%v). Nothing was built or graded.\n"+
		"sboot: fix that, or move it to a folder of your own, then run this again.", e.path, bare(e.err))
}

// bare is the system's error without the path, which the line it goes into says.
func bare(err error) error {
	var pe *os.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		return pe.Err
	case errors.As(err, &le):
		return le.Err
	}
	return err
}

func (e *errInTheWay) Unwrap() error { return e.err }

// ourCopy: see keepHers.
func ourCopy(file, fresh, was string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	want, err := os.ReadFile(fresh)
	return sha256hex(b) == was || err == nil && bytes.HasPrefix(want, b)
}

// freeName is a name for what stands at `rel`: nothing in either folder has it.
func freeName(rel string, dirs ...string) string {
	for i := 1; ; i++ {
		name := rel + ".yours"
		if i > 1 {
			name += "-" + strconv.Itoa(i)
		}
		if !slices.ContainsFunc(dirs, func(dir string) bool { _, err := os.Lstat(filepath.Join(dir, name)); return err == nil }) {
			return name
		}
	}
}

// makeLink is os.Symlink; a test takes the right to make one away, as Windows does.
var makeLink = os.Symlink

// copyTree links or copies whatever `from` is; a link stays the link it is, and one that cannot be
// made again, a Windows junction or any where nobody may make one, is removed and said.
func copyTree(from, to string) error {
	st, err := os.Lstat(from)
	if os.IsNotExist(err) {
		return nil // another command repaired this one first: what is gone needs no carrying
	}
	if err != nil {
		return err
	}
	switch {
	case isLink(st.Mode()):
		if target, err := os.Readlink(from); err == nil && st.Mode()&os.ModeSymlink != 0 && makeLink(target, to) == nil {
			return nil
		}
		return dropLink(from)
	case !st.IsDir():
		if os.Link(from, to) == nil {
			return nil
		}
		if !st.Mode().IsRegular() {
			return errors.New("it is not a file")
		}
		return syncFile(from, to, st.Mode().Perm())
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	if err := os.Mkdir(to, 0o755); err != nil {
		return err
	}
	for _, e := range entries {
		if err := copyTree(filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
			return err
		}
	}
	return os.Chmod(to, st.Mode().Perm())
}

// sayMoved names what a repair renamed in `dir`, to make room for `what`.
func sayMoved(what, dir string, moved [][2]string) {
	var names []string
	for _, m := range moved {
		names = append(names, m[0]+" is now "+m[1])
	}
	if len(names) > 0 {
		fmt.Fprintf(os.Stderr, "sboot: note: sboot renamed these, to make room for %s: %s\n"+
			"sboot: they did not come with the course, or were changed since. sboot does not use the renamed ones. To keep one, move it to a folder of your own. The folder is '%s'.\n", what, someOf(names), dir)
	}
}

func (s spec) sibling(version string) spec {
	return spec{course: s.course, version: version, dir: filepath.Join(filepath.Dir(s.dir), version)}
}

// cachedManifest reads the manifest this spec version was materialised from
// (written beside it by `materialise`). Offline it is the only record of which labs
// the course HAS, as opposed to which ones have been downloaded — which is what
// separates a mistyped lab name from one that simply has not been fetched yet.
//
// Best effort: nil for a cache written before spec.json existed, and possibly a
// version or two behind the course, which is why its callers say so.
func (s spec) cachedManifest() *specManifest {
	b, err := readPlain(filepath.Join(s.dir, "spec.json"))
	if err != nil {
		return nil
	}
	var m specManifest
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// cachedLabs lists the labs this spec version can grade offline, sorted.
func (s spec) cachedLabs() []string {
	var out []string
	for _, stage := range s.labsPresent() {
		if s.wholeLab(stage) {
			out = append(out, stage)
		}
	}
	return out
}

// labsPresent lists the labs this spec version has on disk, whole or not, sorted.
func (s spec) labsPresent() []string {
	entries, err := os.ReadDir(s.labsDir())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && s.hasLab(e.Name()) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// ── where things live ───────────────────────────────────────────────────────────

// cacheDir is the sboot DATA directory — our tests and grader, as opposed to
// ~/.config/sboot/state.json which holds the learner's own state (the failure-ladder
// counters). The pairing is deliberate: XDG config for state, XDG data for data.
func cacheDir() (string, error) {
	return dataDirFor(runtime.GOOS, os.Getenv, os.UserHomeDir)
}

// dataDirFor is cacheDir with the OS, the environment and the home directory
// injected.
//
// WHY THE INDIRECTION. `scripts/install.sh` has to write its install marker into
// THIS directory — written for a reader that decides whether it may replace the
// binary (the CLI release policy §4; `sboot upgrade` decides from the binary's path
// today, see installMarkerName) — so a shell script and this Go function
// must agree about where it is, on each OS, forever. A test can only prove that on
// the machine it runs on unless the OS is a parameter, and the machine doing the
// fixing is a Linux one. Same idiom, same reason, as `tarGzDirSep` in archive.go:
// a rule nobody can watch go green is a rule nobody has verified.
// (harness/cache_test.go compares both against the script's own resolver.)
func dataDirFor(goos string, getenv func(string) string, userHome func() (string, error)) (string, error) {
	if d := getenv("SBOOT_CACHE_DIR"); d != "" {
		return d, nil
	}
	switch goos {
	case "windows":
		// %LOCALAPPDATA% — machine-local, not roamed. A cargo target dir has no
		// business being synced to a domain profile.
		if d := getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "sboot"), nil
		}
	case "darwin":
		home, err := userHome()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "sboot"), nil
	}
	if d := getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "sboot"), nil
	}
	home, err := userHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "sboot"), nil
}

// installMarkerName is the file `scripts/install.sh` drops beside the cache to
// record HOW this binary was installed, so a later reader can tell a curl install
// from Homebrew, a distro package or a `go install` — "refuse rather than fight",
// and every refusal names the command that does work. Only the tests read the
// marker so far; `sboot upgrade` (sboot-v0.19.0) tells who owns the binary from
// its path and SBOOT_INSTALL_METHOD (selfupdate.go packageManagerFor).
//
// It has to be written by the FIRST release or the first cohort is permanently
// undetectable: nothing can retroactively add a marker to an install that already
// happened, and path heuristics alone cannot tell a curl install from a manual
// download.
const installMarkerName = "install.json"

func courseCacheDir(course string) (string, error) {
	base, err := cacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "courses", course), nil
}

// currentVersion reads the pointer file. Empty means nothing is cached yet.
func currentVersion(course string) string {
	dir, err := courseCacheDir(course)
	if err != nil {
		return ""
	}
	b, err := readPlain(filepath.Join(dir, "current"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// setCurrentVersion flips the pointer. Written to a temp file and renamed, so a
// crash mid-write can never leave a pointer to a half-fetched spec.
func setCurrentVersion(course, version string) error {
	dir, err := courseCacheDir(course)
	if err != nil {
		return err
	}
	if err := ownDir(dir); err != nil {
		return err
	}
	dropTemps(dir)
	if err := putFile(filepath.Join(dir, "current"), []byte(version+"\n"), 0o644); err != nil {
		if currentVersion(course) == version {
			return nil // another process moved it there first
		}
		return err
	}
	return nil
}

// cachedSpec returns the spec the pointer names, if it is materialised.
func cachedSpec(course string) (spec, bool) {
	v := currentVersion(course)
	if !plainName(v) {
		return spec{}, false
	}
	dir, err := courseCacheDir(course)
	if err != nil {
		return spec{}, false
	}
	s := spec{course: course, version: v, dir: filepath.Join(dir, v)}
	if !s.materialised() {
		return spec{}, false
	}
	return s, true
}

// courseGrader is the course's build manifest as of the last time we spoke to the
// platform, read back out of the spec.json `materialise` cached alongside the tests.
//
// It has to come from the cache rather than from a live call, for the same reason
// the tests do: `sboot test` must grade with no network at all. A course cached
// before the platform started sending this (or one that never overrode it) yields
// the zero value, and grade.go falls back to the Rust/QEMU defaults — so an older
// cache keeps building exactly as it did.
func courseGrader(course string) specGrader {
	if m, ok := cachedManifest(course); ok {
		return m.Grader
	}
	// Nothing cached: the manifest this run fetched is the answer, not "unknown"
	// (G356). The cache stays first so a materialised spec — the thing every
	// later command grades against — is never outranked by an earlier fetch.
	if m, ok := fetchedManifest[course]; ok {
		return m.Grader
	}
	return specGrader{}
}

// cachedManifest is the last manifest we stored for a course, or false.
//
// Split out of courseGrader (2026-09-02) when `sboot repo` grew a second reader:
// it needs the ARTIFACT name to propose a repo, and it runs inside a workspace
// where the network may be off. Everything the two callers share is the reason
// this reads a file instead of asking: a cached course must keep working
// offline, and a manifest field nobody sent yields the zero value, which every
// reader here treats as "fall back to what this course was already called".
func cachedManifest(course string) (specManifest, bool) {
	s, ok := cachedSpec(course)
	if !ok {
		return specManifest{}, false
	}
	b, err := readPlain(filepath.Join(s.dir, "spec.json"))
	if err != nil {
		return specManifest{}, false
	}
	var m specManifest
	if err := json.Unmarshal(b, &m); err != nil {
		debugf("cached spec.json for %s is unreadable (%v); using the defaults", course, err)
		return specManifest{}, false
	}
	return m, true
}

// workspacePrefix is the brand half of a workspace's name. It is the lowercase
// spelling of brandName (main.go), kept beside the one function that uses it.
const workspacePrefix = "sourceboot-"

// workspaceName is the folder `sboot start` unpacks into: `sourceboot-<course>`
// (`sourceboot-rust-for-beginners`). Puneet's ruling of 2026-10-07 replaced P-11's
// `<artifact>-sb` (2026-09-02): the folder alone did not say which course it was.
// The course id is what the learner typed, so `ls` months later answers "which
// course" by itself, and two courses that build the same thing (kernel-in-rust and
// kernel-in-c, both `kernel`) can no longer collide on one name.
//
// No workspace on anyone's disk is renamed: `sboot` finds a course by its
// sboot.toml, never by its folder's name, so a `word-game-sb` made by 0.18.0 and
// earlier keeps working where it is (ledger G645).
func workspaceName(course string) string {
	return workspacePrefix + course
}

// repoName is the private GitHub repo `sboot repo` proposes: the same name as the
// folder, so what a learner types and what a reader finds on GitHub agree.
func repoName(course string) string {
	return workspaceName(course)
}

// ── the edge of sboot's own folder (decision B218; G5331, G5332) ─────────────────────
//
// Below courses/<course>/ everything is this program's, and it may replace or remove anything
// there. What it never does is write or delete THROUGH A LINK, symbolic or hard, a Windows junction
// included: what a link leads to is somewhere else, and hers. So every place it puts, repairs or
// removes a file passes `gate`, which wants each folder on the way to be a plain one, and every write
// is a new file renamed into place (putFile). A link in the way is removed, with one line said, and
// what it leads to is not touched; it is never a refusal.
//
// The edge is below `courses`: the data folder, or `courses`, may be a link to another disk. Two
// things pass it on purpose: work/<key>/os, our own link to her project (linkOSTree), and what a
// course's build and the engine write in work/<key>/build and target. And it is a look and then an
// act: a link that another program puts there between the two is followed.

// linkLine says that a link was removed. The words are the product manager's.
const linkLine = "sboot: note: sboot removed the link '%s', because its own files go there. Only the link is gone: what it pointed to was left as it is. sboot downloads its files again if it needs them.\n"

// isLink: a symbolic link, or what Windows has besides, a junction first of all, which Go calls
// irregular (since 1.23; grader/treepolicy.go tests both).
func isLink(m os.FileMode) bool {
	return m&os.ModeSymlink != 0 || m&os.ModeIrregular != 0 && !m.IsDir()
}

// dropLink removes what stands at `p` when it is a link, and says so once it is gone.
func dropLink(p string) error {
	st, err := os.Lstat(p)
	if err != nil || !isLink(st.Mode()) {
		return nil
	}
	if err := os.Remove(p); os.IsNotExist(err) {
		return nil // another process did, and said it
	} else if err != nil {
		return &errInTheWay{p, err}
	}
	fmt.Fprintf(os.Stderr, linkLine, p)
	return nil
}

// what gate does about a link on the way, and about a folder that is not there.
const (
	dropLinks   = 1 << iota // remove it; without this, it is an error
	makeFolders             // make it; without this, the look ends there
)

// gate looks at every folder from the course's down to `dir`.
func gate(dir string, do int) error {
	base, err := cacheDir()
	if err != nil {
		return err
	}
	base = filepath.Join(base, "courses")
	// Absolute, both: SBOOT_CACHE_DIR may be a relative path, and revealDir's is not.
	if base, err = filepath.Abs(base); err != nil {
		return err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return err
	}
	rel, err := filepath.Rel(base, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return errNotPlain(dir)
	}
	if do&makeFolders != 0 {
		if err := os.MkdirAll(base, 0o755); err != nil {
			return err
		}
	}
	p := base
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, name)
		if do&dropLinks != 0 {
			if err := dropLink(p); err != nil {
				return err
			}
		}
		st, err := os.Lstat(p)
		if os.IsNotExist(err) {
			if do&makeFolders == 0 {
				return nil
			}
			if err := os.Mkdir(p, 0o755); err != nil && !os.IsExist(err) {
				return err
			}
			st, err = os.Lstat(p) // another process may have made it
		}
		switch {
		case err != nil:
			return err
		case isLink(st.Mode()):
			return errNotPlain(p)
		case !st.IsDir() && do&makeFolders == 0:
			return nil // a file: nothing is below it
		case !st.IsDir():
			return &errInTheWay{p, syscall.ENOTDIR}
		}
	}
	return nil
}

func errNotPlain(p string) error { return fmt.Errorf("'%s' is not a plain folder", p) }

// ownDir makes a folder of ours, whatever link was in its way.
func ownDir(dir string) error { return gate(dir, dropLinks|makeFolders) }

// ownPlace is ownDir of the folder `p` goes in, and `p` is no link.
func ownPlace(p string) error {
	if err := ownDir(filepath.Dir(p)); err != nil {
		return err // and no look at `p`, which may be behind the link
	}
	return dropLink(p)
}

// putFile makes `p`, in a folder gate has looked at, hold exactly this. One that does is not touched:
// a build goes by its date. Any other is replaced by a new file renamed over it, never written in
// place: in place, a hard link would carry the write to a file of hers elsewhere, and a full disk
// would leave half a file.
func putFile(p string, b []byte, mode os.FileMode) error {
	if err := dropLink(p); err != nil {
		return err
	}
	if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
		if have, err := os.ReadFile(p); err == nil && bytes.Equal(have, b) {
			return nil
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), tempPrefix+hex.EncodeToString(random[:])+tempSuffix)
	// O_EXCL: a new file, whatever is there.
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	err = errors.Join(err, f.Close())
	for try := 1; err == nil; try++ {
		if err = os.Rename(tmp, p); err == nil {
			return nil
		}
		// Windows: a virus scanner or another sboot can hold the file for a moment.
		if runtime.GOOS != "windows" || try == 6 {
			break
		}
		time.Sleep(time.Duration(try) * 50 * time.Millisecond)
		err = nil
	}
	_ = os.Remove(tmp)
	return err
}

// tempPrefix and tempSuffix are the name of a file putFile is writing; one that stays is from a
// process killed there (dropTemps). A leading dot and .tmp: no version, no lab, and no file of hers.
const tempPrefix, tempSuffix = ".sboot-", ".tmp"

// dropTemps removes what processes killed in putFile left in a folder gate has looked at. Only an old
// one: another process may be writing.
func dropTemps(dir string) {
	for _, name := range dirEntries(dir) {
		if len(name) == len(tempPrefix)+16+len(tempSuffix) && strings.HasPrefix(name, tempPrefix) && strings.HasSuffix(name, tempSuffix) {
			if st, err := os.Lstat(filepath.Join(dir, name)); err == nil && time.Since(st.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
	}
}

// noteDir makes the folder of a note of ours, which is best effort, and removes nothing for it: a
// run offline cannot download what a link it removed led to.
func noteDir(dir string) error { return gate(dir, makeFolders) }

// ── fetching ────────────────────────────────────────────────────────────────────

func offline() bool { return os.Getenv("SBOOT_OFFLINE") != "" }

func fetchManifest(course string) (*specManifest, error) {
	if offline() {
		return nil, errors.New("SBOOT_OFFLINE is set")
	}
	req, err := authedRequest("GET", apiURL()+"/api/v1/courses/"+course+"/spec", nil)
	if err != nil {
		return nil, err
	}
	resp, err := send(&http.Client{Timeout: manifestTimeout}, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m specManifest
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m)

	// "ANSWERED" IS A PROPERTY OF THE STATUS LINE, NOT OF THE BODY'S CONTENT TYPE
	// (2026-09-04, wave-B finding #1 over review finding R-161). The decode used to
	// run FIRST, so a refusal whose body is not JSON — a corporate proxy, a captive
	// portal, a Cloudflare or Vercel protection page — came back as a plain
	// `fmt.Errorf("HTTP %d: …")`. `errors.As(cause, &apiError)` is false for that,
	// so `sboot fetch`, since retired, classified a 401 or a 403 as "the platform could
	// not be reached" and then offered `rm -rf <course cache>` as the remedy: following it destroys
	// the only offline copy of that course's tests and fails identically. Measured
	// against a real httptest server answering 401 with an HTML body, on the exact
	// two statuses G211 names.
	//
	// So the status is checked before the body is trusted, and a non-200 we could
	// not parse still returns an *apiError — it says so in the message rather than
	// pretending to a sentence the platform never sent.
	if resp.StatusCode != http.StatusOK {
		msg := m.Err
		noSentence := decodeErr != nil || msg == ""
		if decodeErr != nil {
			msg = fmt.Sprintf("HTTP %d (unparseable response body)", resp.StatusCode)
		} else if msg == "" {
			msg = "unexpected response"
		}
		if resp.StatusCode == http.StatusForbidden && planWord(m.Lock) {
			courseShut[course] = true
		}
		return nil, &apiError{status: resp.StatusCode, msg: msg, renamedTo: m.RenamedTo, noSentence: noSentence}
	}
	// A 200 whose body will not parse stays a TRANSPORT failure on purpose: the
	// status line says "here is your manifest" and what arrived was not one, which
	// is interception or corruption rather than an answer to this request.
	if decodeErr != nil {
		return nil, fmt.Errorf("HTTP %d: %w", resp.StatusCode, decodeErr)
	}
	if m.Version == "" || !m.namesAreNames() {
		msg := m.Err
		if msg == "" {
			msg = "unexpected response"
		}
		return nil, &apiError{status: resp.StatusCode, msg: msg, renamedTo: m.RenamedTo}
	}
	fetchedManifest[course] = m
	noteSignIn() // it is served to an account alone
	return &m, nil
}

// namesAreNames: the version and the labs' names become folders of ours, so each has to be plainly a
// name (G5335). One is not: the manifest is no answer, before any path is built from it.
func (m *specManifest) namesAreNames() bool {
	for _, l := range m.Labs {
		if !plainName(l.Stage) {
			return false
		}
	}
	return plainName(m.Version) && !slices.Contains([]string{"work", "current", "ran"}, strings.ToLower(m.Version))
}

var nameForm = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,127}$`)

// plainName; IsLocal is for the names Windows keeps for itself, NUL and the like.
func plainName(name string) bool {
	return nameForm.MatchString(name) && !strings.HasSuffix(name, ".") && filepath.IsLocal(name)
}

// fetchedManifest keeps every manifest THIS RUN fetched — whole, so the next
// pre-cache reader (tree, artifact, requirements) needs no memo of its own — for
// the same reason status.go's manifestMemo keeps the lab list: on a fresh machine
// `sboot start` fetches the manifest and writes the workspace files BEFORE the
// spec is materialised into the cache (the Ctrl-C property, main.go runStart),
// and courseGrader read only the cache — so a fresh machine's first README was
// written for "an unknown course", which defaults to an OS course, and said
// "the boot code, the kernel" and `qemu-system-x86_64` to a rust-for-systems
// learner (Windows lap of sboot-v0.15.0, 2026-09-23; the old F00-2 shape, back on
// the one machine every learner starts on). Per process, never persisted; tests
// reset it with the other memos (status_test.go resetOrientationForTests).
var fetchedManifest = map[string]specManifest{}

// fetchBundle downloads a gzipped tar and extracts it over dest.
func fetchBundle(url, dest string) error {
	if offline() {
		return errors.New("SBOOT_OFFLINE is set")
	}
	req, err := authedRequest("GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := send(&http.Client{Timeout: bundleTimeout}, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Err  string `json:"error"`
			Lock string `json:"lock"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		if e.Err == "" {
			e.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return &apiError{status: resp.StatusCode, msg: e.Err, lock: e.Lock}
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	return extractTarGz(resp.Body, dest)
}

// fetchTooling downloads the course's build tooling, unpacks it aside, and puts it into the
// version only when the whole archive has arrived (G5047). Entry by entry, engineMarker last:
// it is all hasTooling asks for. An entry the bundle does not have stays, unstaged (ownPaths).
func fetchTooling(s spec) error {
	tmp, err := partialDir(s)
	if err != nil {
		return err
	}
	defer dropPartial(tmp)
	fresh := spec{dir: filepath.Join(tmp, "new")}
	if err := fetchBundle(apiURL()+"/api/v1/courses/"+s.course+"/spec/engine", fresh.dir); err != nil {
		return err
	}
	if !fresh.hasTooling() {
		return fmt.Errorf("the download holds no %s", engineMarker)
	}
	own, only := sumFiles(fresh.dir, func(rel string) bool { return notTooling[rel] }), map[string]bool{}
	for _, name := range dirEntries(fresh.dir) {
		only[name] = true
	}
	if err := ownDir(s.dir); err != nil {
		return err
	}
	moved, err := keepHers(s.dir, fresh.dir, own, readList(s.placedPath(toolingList)), only)
	if err != nil {
		return err
	}
	if err := replaceEntries(fresh.dir, s.dir, tmp, engineMarker); err != nil {
		return err
	}
	writeList(s.placedPath(toolingList), own)
	sayMoved("the course's build files", s.dir, moved)
	return nil
}

// notTooling is what a version directory holds beside the tooling bundle's own entries.
var notTooling = map[string]bool{"labs": true, judgeDir: true, "spec.json": true}

// fetchJudge downloads the grading engine for THIS platform and proves it is the
// binary the manifest describes before leaving it somewhere executable.
//
// ── WHY THE DIGEST CHECK IS NOT OPTIONAL ───────────────────────────────────────
// Every other bundle this file fetches is data. This one is a program we are about
// to run, so it is held to the bar scripts/install.sh already holds the CLI itself
// to: compare against a digest that arrived by a different message, and fail CLOSED
// naming the mismatch. A half-finished download is the everyday case and would
// otherwise surface as "exec format error" mid-grade.
//
// The digest comes from the spec manifest, which is fetched over the same TLS
// connection, so this is an INTEGRITY check and not a signature: it proves the bytes
// on disk are the bytes the platform meant to send, not that the platform is
// trustworthy. Saying so plainly matters more than the check does — an integrity
// check described as a security boundary is how a security boundary stops getting
// built.
//
// It is unpacked aside, checked there, and renamed into place, so what a cut download leaves
// never stands where the engine does (G5047).
func fetchJudge(s spec, m *specManifest) error {
	course := s.course
	key := platformKey()
	want, ok := m.Judge.Platforms[key]
	if !ok || want.Digest == "" {
		return fmt.Errorf("%s publishes no grading engine for %s.\n"+
			"  Supported: %s", course, key, strings.Join(sortedKeys(m.Judge.Platforms), " "))
	}
	tmp, err := partialDir(s)
	if err != nil {
		return err
	}
	defer dropPartial(tmp)
	if err := fetchBundle(apiURL()+"/api/v1/courses/"+course+"/spec/judge?platform="+key, tmp); err != nil {
		return err
	}

	bin := spec{dir: tmp}.judgePath()
	b, err := os.ReadFile(bin)
	if err != nil {
		return fmt.Errorf("the grading engine bundle for %s carried no %s/%s: %w",
			key, judgeDir, judgeName+exeSuffix(), err)
	}
	if got := sha256hex(b); got != want.Digest {
		return fmt.Errorf("the grading engine for %s does not match its published digest\n"+
			"  expected %s\n  got      %s\n"+
			"  Nothing was run. Try again; if it persists the download is being altered",
			key, want.Digest, got)
	}
	// The tar carries a mode, but bundles are built by allowlist and a mode is one
	// more thing that can be wrong in a way that only shows up on someone else's
	// machine. Set it here, where it is checked.
	if err := os.Chmod(bin, 0o755); err != nil {
		return fmt.Errorf("could not make the grading engine executable: %w", err)
	}
	name, was := filepath.Base(bin), readList(s.placedPath(engineList))
	if was == nil {
		was = fileSums{engineMarker: engineLicense}
	}
	own, only := sumFiles(filepath.Dir(bin), nil), map[string]bool{}
	for _, entry := range dirEntries(filepath.Dir(bin)) {
		only[entry] = true
	}
	if old := s.cachedManifest(); old != nil {
		was[name] = old.Judge.Platforms[key].Digest
	}
	dir := filepath.Dir(s.judgePath())
	if err := ownDir(dir); err != nil {
		return err
	}
	moved, err := keepHers(dir, filepath.Dir(bin), own, was, only)
	if err != nil {
		return err
	}
	if err := replaceEntries(filepath.Dir(bin), dir, tmp, name); err != nil {
		return err
	}
	if beside := own.without(func(p string) bool { return p == name }); len(beside) > 0 { // an empty list is none
		writeList(s.placedPath(engineList), beside)
	}
	sayMoved("the course's grading engine", dir, moved)
	return nil
}

func sortedKeys(m map[string]specJudgeBinary) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// freshCopy is what puts a broken copy of ours right (materialise, fetchLab).
const freshCopy = "run `sboot test` again while connected: it downloads a fresh copy"

// judgeBinary is how harness/grade.go gets the engine: the path, or an error saying
// why there is no grading today.
//
// It re-verifies the digest against the CACHED manifest, so the check survives
// offline and covers the window between the download and this run — a truncated
// file, a half-finished disk. It is deliberately not described as tamper protection:
// anything that can rewrite the binary can rewrite the spec.json beside it.
func judgeBinary(course string) (string, error) {
	s, ok := cachedSpec(course)
	if !ok {
		return "", fmt.Errorf("no grading engine cached for %s — "+freshCopy, course)
	}
	path := s.judgePath()
	b, err := readPlain(path)
	if err != nil {
		return "", fmt.Errorf("the grading engine is missing from %s (%w) — "+freshCopy, s.dir, err)
	}
	m := s.cachedManifest()
	if m == nil {
		return "", fmt.Errorf("the cached spec for %s has no manifest to verify the grading engine "+
			"against — "+freshCopy, course)
	}
	want, ok := m.Judge.Platforms[platformKey()]
	if !ok || want.Digest == "" {
		return "", fmt.Errorf("the cached spec for %s publishes no grading engine for %s — "+freshCopy,
			course, platformKey())
	}
	if got := sha256hex(b); got != want.Digest {
		return "", fmt.Errorf("the cached grading engine does not match its published digest\n"+
			"  expected %s\n  got      %s\n"+
			"  Nothing was run: "+freshCopy, want.Digest, got)
	}
	return path, nil
}

// fetchLab downloads one lab's tests into a spec version: `sboot test`,
// `sboot start` and bringLab all come through here.
func fetchLab(s spec, stage string) error {
	err := placeLab(s, stage, func(dir string) error {
		err := fetchBundle(apiURL()+"/api/v1/courses/"+s.course+"/spec/labs/"+stage, dir)
		if err == nil {
			labOpen[s.course+"/"+stage] = true
		}
		return err
	})
	heardRefusal(s.course, stage, err)
	return err
}

// placeLab puts a lab into a spec version WHOLE or not at all: `fill` writes labs/<stage>
// under a temporary directory, and only a fill that finished is renamed into place. A lab.toml
// in labs/<stage> is all hasLab asks for, so a lab unpacked where it belongs passes for a
// cached one from its first file on, and correct code then fails the tests that never
// arrived (G5031).
func placeLab(s spec, stage string, fill func(dir string) error) error {
	tmp, err := partialDir(s)
	if err != nil {
		return err
	}
	defer dropPartial(tmp)
	if err := fill(tmp); err != nil {
		return err
	}
	whole := spec{dir: tmp}
	if !whole.hasLab(stage) {
		return fmt.Errorf("the download for %s holds no tests for it", stage)
	}
	own, dir := sumFiles(whole.labDir(stage), nil), s.labDir(stage)
	if err := ownPlace(dir); err != nil {
		return err
	}
	moved, err := keepHers(dir, whole.labDir(stage), own, readList(s.placedPath(stage)), nil)
	if err != nil {
		return err
	}
	if st, err := os.Lstat(dir); err == nil && !st.IsDir() { // a file of hers
		name := freeName(stage, s.labsDir())
		if err := os.Rename(dir, filepath.Join(s.labsDir(), name)); err != nil {
			return &errInTheWay{dir, err}
		}
		sayMoved("the tests of "+stage, s.labsDir(), [][2]string{{stage, name}})
	}
	if err := replace(whole.labDir(stage), dir, filepath.Join(tmp, "replaced")); err != nil {
		return &errInTheWay{dir, err}
	}
	writeList(s.placedPath(stage), own)
	sayMoved("the tests of "+stage, dir, moved)
	var names []string
	for _, m := range moved {
		if isDir(filepath.Join(dir, m[1])) {
			m[1] += "/"
		}
		names = append(names, m[1])
	}
	if len(names) > 0 {
		s.say(stage, names)
	}
	return nil
}

// replace renames `src` over `dest`, both files or both directories; what stood there goes to
// `aside`, and comes back when the rename fails for good. When something else put the same
// content at `dest` first, that is success.
//
// A file replaces a file in one step. A directory cannot be renamed onto one that holds files
// (on Windows, onto any), so that one steps aside first. The tries are for another process
// doing the same, and for Windows, where a virus scanner can hold a file it is reading for a
// moment, and a directory with an open file does not move.
func replace(src, dest, aside string) error {
	kept, stays := "", error(nil)
	for try := 0; ; try++ {
		err := os.Rename(src, dest)
		if err == nil {
			return nil
		}
		if f := sumFiles(src, nil); len(f) > 0 && len(f.wrong(dest)) == 0 {
			return nil
		}
		if try == 5 {
			if kept != "" {
				_ = os.Rename(kept, dest)
			}
			if stays != nil {
				return stays
			}
			return err
		}
		to := fmt.Sprintf("%s-%d", aside, try)
		if _, err := os.Lstat(dest); err == nil {
			writeSealed(to+asideFrom, dest)
		}
		if stays = os.Rename(dest, to); stays == nil {
			kept = to
			continue
		} else if os.IsNotExist(stays) {
			stays = nil
		}
		time.Sleep(time.Duration(try+1) * 50 * time.Millisecond)
	}
}

// replaceEntries replaces each entry of `dest` with `src`'s, `last` after all the others: it is
// the one whose presence says the rest is there.
func replaceEntries(src, dest, tmp, last string) error {
	if err := ownDir(dest); err != nil {
		return err
	}
	var names []string
	for _, name := range dirEntries(src) {
		if name != last {
			names = append(names, name)
		}
	}
	for _, name := range append(names, last) {
		if err := replace(filepath.Join(src, name), filepath.Join(dest, name), filepath.Join(tmp, "replaced-"+name)); err != nil {
			return err
		}
	}
	return nil
}

// partialDir makes the directory a download is unpacked into, and removes those killed
// processes left. It is in the course's work/: the same disk as the version, and the one name
// every released binary skips when it lists versions (pruneOldSpecs). It is not inside the
// version, whose every entry stageRun stages. Its name carries this process's id, so the next
// call can tell a directory a killed process left from one still being filled.
func partialDir(s spec) (string, error) {
	work := filepath.Join(filepath.Dir(s.dir), "work")
	if err := ownDir(work); err != nil {
		return "", err
	}
	sweepPartial(work)
	return os.MkdirTemp(work, fmt.Sprintf("%s%d-*", partialPrefix, os.Getpid()))
}

// sweepPartial removes the directories killed processes left (partialDir).
func sweepPartial(work string) {
	if gate(work, dropLinks) != nil {
		return
	}
	for _, name := range dirEntries(work) {
		if pid := 0; strings.HasPrefix(name, partialPrefix) {
			if _, err := fmt.Sscanf(name[len(partialPrefix):], "%d-", &pid); err == nil && !processAlive(pid) {
				dropPartial(filepath.Join(work, name))
			}
		}
	}
}

// asideFrom ends the name of the note that says where what was set aside stood (replace).
const asideFrom = ".from"

// dropPartial removes a directory partialDir made. What was set aside there and has not been
// replaced goes back first: a file of hers may be in it. When it cannot, the directory stays, and
// the next download tries again (G5337).
func dropPartial(tmp string) {
	if dropLink(tmp) != nil {
		return
	}
	base := filepath.Dir(filepath.Dir(tmp)) // the course's folder
	for _, note := range dirEntries(tmp) {
		if aside, ok := strings.CutSuffix(note, asideFrom); ok {
			to := readSealed(filepath.Join(tmp, note))
			rel, err := filepath.Rel(base, to)
			if _, there := os.Lstat(to); err == nil && filepath.IsLocal(rel) && os.IsNotExist(there) {
				if noteDir(filepath.Dir(to)) == nil {
					_ = os.Rename(filepath.Join(tmp, aside), to)
				}
				if _, still := os.Lstat(filepath.Join(tmp, aside)); still == nil {
					return
				}
			}
		}
	}
	// A folder of hers that is read-only was carried over; the old one empties only when it is not.
	_ = filepath.WalkDir(tmp, func(p string, d os.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	_ = os.RemoveAll(tmp)
}

// partialPrefix begins the name of a directory partialDir made: fetch-<pid>-<random>.
const partialPrefix = "fetch-"

// processAlive reports whether a process with this id runs on this machine; when the system
// will not say, the answer is yes, and the directory waits for a later fetch.
func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false // Windows: no such process
	}
	defer p.Release()
	return runtime.GOOS == "windows" || !errors.Is(p.Signal(syscall.Signal(0)), os.ErrProcessDone)
}

// ensureSpec is the one entry point `sboot test`/`submit`/`start` use: make sure a
// spec version is on disk, and that it holds this lab's tests.
//
// The order of the branches is the offline guarantee. A cached spec that already has
// the lab, whole (wholeLab), is usable, so the network call is an OPTIMISATION and every failure of it
// falls through to that cache. Only a learner with nothing cached and no network gets
// an error — and that error names the real problem instead of blaming the toolchain.
//
// `stage` may be "" to mean "just make sure a spec exists" (used by `sboot start`).
func ensureSpec(course, stage string) (spec, error) {
	have, _ := cachedSpec(course)
	target, err := prepareSpec(course, stage)
	if err != nil {
		return spec{}, err
	}
	if err := useSpec(have, target); err != nil {
		return spec{}, err
	}
	return target, nil
}

// prepareSpec is ensureSpec up to the pointer: the version it returns is usable and not yet
// current.
func prepareSpec(course, stage string) (spec, error) {
	have, haveOK := cachedSpec(course)
	labAsked[course+"/"+stage] = true
	haveLab := haveOK && (stage == "" || have.wholeLab(stage))

	// still is haveLab after files were moved: the fallback may have been reached through a link
	// that is gone now (materialise).
	still := func() bool {
		return haveLab && have.materialised() && (stage == "" || have.wholeLab(stage))
	}

	m, err := fetchManifest(course)
	if err != nil {
		// THE SECOND BRANCH THAT DOES NOT FAIL OPEN (2026-09-01), and it has to sit
		// ABOVE the fail-open rather than beside it. The rule below is "a cached
		// spec beats a network problem", and a rename is not a network problem: the
		// platform answered, and the answer was that this workspace is pointed at an
		// id that no longer exists. Falling back to the cache there is the WORST
		// available outcome — the learner keeps grading against frozen tests, forever,
		// with the reason on a debugf line nobody reads, while `sboot submit` files
		// rows the judge refuses. So a rename is reported by name, once, and the fix
		// is one line of sboot.toml.
		//
		// Structural, not textual: the platform says `renamed_to`, so this never has
		// to match on an error string. An older platform sends nothing and this
		// branch cannot fire.
		var re *apiError
		if errors.As(err, &re) && re.renamedTo != "" {
			return spec{}, fmt.Errorf("%s", re.msg)
		}
		// FAIL OPEN. Losing the freshness check costs a warning; refusing to grade
		// because a laptop is on a plane costs the product's offline promise. A sign-in
		// that ended is neither: the files here go when this command ends (clearSignedOut).
		if haveLab && !signInEnded {
			debugf("spec freshness check skipped (%v); using cached spec %s", err, have.version)
			return have, nil
		}
		var ae *apiError
		if errors.As(err, &ae) {
			// A 401 names the way in (QA WK1-C-4, G918): `sboot test <stage>` and
			// `sboot hint <stage>` end here, and the bare refusal
			// left a signed-out learner with nothing to type. whoami's two lines.
			if signInEnded { // she was signed in here: "not connected yet" is not what happened
				way := fmt.Sprintf("Reconnect with `sboot login`, or paste a fresh token from %s/account into SBOOT_TOKEN.", siteURL())
				if refusedVariable() {
					way = "P" + freshTokenWay()[1:]
				}
				return spec{}, fmt.Errorf("cannot fetch the tests for %s: this computer's sign-in no longer works.\n  %s", course, way)
			}
			if ae.status == http.StatusUnauthorized && refusedVariable() {
				return spec{}, fmt.Errorf("cannot fetch the tests for %s: %s\n  P%s", course, ae.msg, freshTokenWay()[1:])
			}
			if ae.status == http.StatusUnauthorized {
				return spec{}, fmt.Errorf("cannot fetch the tests for %s: %s\n"+
					"  not connected yet — run `sboot login`.\n"+
					"  no browser here? paste a token from %s/account:  %s", course, ae.msg, siteURL(), tokenSetLine("<the token>"))
			}
			return spec{}, fmt.Errorf("cannot fetch the tests for %s: %s", course, ae.msg)
		}
		// TWO DIFFERENT PROBLEMS, and until 2026-08-02 both were reported as the
		// second one. "no tests cached for os-rust" sends a learner whose course is
		// cached off to re-download a course they already have — when the real answer
		// is either a mistyped lab name or one lab they have never opened.
		if haveOK {
			return spec{}, offlineLabError(have, stage, err)
		}
		return spec{}, fmt.Errorf("the tests for %s are not on this machine, and %s cannot be reached (%v).\n"+
			"  Your code was not judged. %s, then run the same command again.", course, siteHost(), err, backOnline())
	}

	// A lab the course has not published has no bundle to fetch; say so plainly
	// rather than after a failed download.
	if stage != "" && m.lab(stage) == nil {
		return spec{}, fmt.Errorf("course %s has no lab %q", course, stage)
	}

	// THE ONE PLACE THIS FILE DOES NOT FAIL OPEN. Everything above falls back to the
	// cache when the network disappoints, because losing freshness must not cost the
	// offline promise. This is the opposite case: the platform answered, and the
	// answer was that this binary is too old to be trusted with these tests.
	if err := minCLIRefusal(course, stage, m); err != nil {
		return spec{}, err
	}

	target, err := materialise(course, m)
	var way *errInTheWay
	if errors.As(err, &way) {
		return spec{}, way
	}
	if err != nil {
		// Materialising failed (disk, network mid-download). Same rule: a working
		// cached spec beats a hard stop.
		if still() {
			debugf("could not materialise spec %s (%v); using cached spec %s", m.Version, err, have.version)
			return have, nil
		}
		return spec{}, err
	}

	if stage != "" && !target.wholeLab(stage) {
		if err := fetchLab(target, stage); err != nil {
			if errors.As(err, &way) {
				return spec{}, way
			}
			// A plan that holds the lab shut is an answer, not a network that disappoints: the
			// tests that are here grade nothing (planStops).
			if _, shut := planShut[course][stage]; !shut && still() {
				debugf("could not fetch lab %s (%v); using cached spec %s", stage, err, have.version)
				return have, nil
			}
			refusal := fmt.Errorf("cannot fetch the tests for %s: %w", stage, err)
			// There are tests here, and they were not used: say why.
			for _, s := range []spec{target, have} {
				if s.version != "" && s.hasLab(stage) && !s.wholeLab(stage) {
					refusal = fmt.Errorf("%w\n  The ones on this machine are not whole:\n%s", refusal, s.notWhole(stage))
					break
				}
			}
			return spec{}, refusal
		}
	}

	return target, nil
}

// useSpec makes `target` the current version. Flip the pointer only once the new version is
// genuinely usable, and announce a change. Silence here would recreate the "it passed
// yesterday" confusion that publishing every check exists to remove — data may auto-update,
// but it must say so (the roadmap housekeeping: "data auto-updates, code does not").
func useSpec(have, target spec) error {
	if target.version == have.version {
		return nil
	}
	if err := setCurrentVersion(target.course, target.version); err != nil {
		return err
	}
	if have.version != "" {
		// stderr: it can come after the one JSON object a command prints.
		fmt.Fprintf(os.Stderr, "── the tests for %s were updated (spec %s → %s)\n",
			target.course, have.version, target.version)
	}
	pruneOldSpecs(target.course, target.version)
	return nil
}

// minCLIRefusal is the data-side compatibility floor: an old binary meeting a spec
// that declares it needs a newer one (the CLI release policy §6).
//
// ── WHY A REFUSAL AND NOT A WARNING ────────────────────────────────────────────
// The interface between this binary and a course spec is the `lab.toml` SCHEMA, and
// the TOML decoder's degradation is to IGNORE what it does not understand. So a
// check whose meaning depends on a key this binary has never heard of does not fail
// — it silently scores as though that key were absent. That is a wrong number
// presented as a grade, on a machine we cannot patch, and it is the exact failure
// this whole mechanism was built for. Grading nothing is recoverable; grading wrong
// is not.
//
// It refuses BY NAME on three axes, because a refusal a learner cannot act on is
// just a crash with better grammar: which lab, which version they need, which
// version they have.
//
// A `dev` build is never refused. parseVersion fails on it, versionBelow answers
// false, and that is deliberate rather than accidental — a source build fixes itself
// with `git pull`, and refusing the machine that is developing the fix is absurd.
//
// OFFLINE THIS RULE DOES NOT FIRE, and cannot: it needs a manifest, and offline the
// binary keeps grading against whatever spec it already cached. That is the honest
// limit of a data-side floor, and it is safe for the reason above — an old binary
// with an old spec is a matched pair, and only the NEW spec is the one it cannot
// read correctly.
func minCLIRefusal(course, stage string, m *specManifest) error {
	if !versionBelow(version, m.MinCLI) {
		return nil
	}
	what := "the tests for " + course
	if stage != "" {
		what = stage + "'s tests"
	}
	return fmt.Errorf("%s need sboot %s or newer — this is sboot %s.\n"+
		"  Update: %s · notes: github.com/sourceboot/sboot/releases\n"+
		"  Your code was not judged. This binary would have to guess at part of\n"+
		"  these tests, and a guessed grade is worse than none",
		what, m.MinCLI, version, installCommand())
}

// installCommand is the update instruction that actually works on this OS. The
// curl-pipe-sh line is the documented install path everywhere else; Windows has no
// shell to pipe into, so it gets the releases page instead of an incantation that
// cannot run.
func installCommand() string {
	if runtime.GOOS == "windows" {
		return "download the new sboot.exe from github.com/sourceboot/sboot/releases"
	}
	return "curl -fsSL " + siteURL() + "/install.sh | sh"
}

// offlineLabError explains the cache miss that is NOT "you have nothing cached":
// the course is on disk and only this lab is missing from it.
//
// Offline the two real causes look identical from the outside: a mistyped lab name, or a lab
// this machine has not downloaded. The cached manifest tells them apart without a network call.
func offlineLabError(have spec, stage string, err error) error {
	if m := have.cachedManifest(); m != nil && m.lab(stage) == nil {
		cached := "none yet"
		if labs := have.cachedLabs(); len(labs) > 0 {
			cached = strings.Join(labs, " ")
		}
		return fmt.Errorf("%s has no lab %q — check the name.\n"+
			"  Cached labs: %s (spec %s, the last manifest we saw; the platform is unreachable: %v)",
			have.course, stage, cached, have.version, err)
	}
	if have.hasLab(stage) {
		return fmt.Errorf("the tests for %q on this machine are not whole, and the platform is unreachable (%v).\n"+
			"%s.\n"+
			"  Or %s once and run it: the lab's files are downloaded again, and a file you added stays",
			stage, err, have.notWhole(stage), strings.ToLower(backOnline()[:1])+backOnline()[1:])
	}
	return fmt.Errorf("the tests for %s are not on this machine, and %s cannot be reached (%v).\n"+
		"  Your code was not judged. %s, then run the same command again.", stage, siteHost(), err, backOnline())
}

// backOnline is the first step when a download needs the platform: the variable, when it is what
// stopped this command, whether or not there is a network too (G6995).
func backOnline() string {
	if offline() {
		return "Unset SBOOT_OFFLINE"
	}
	return "Connect"
}

// materialise makes sure <cache>/courses/<course>/<version>/ exists with the engine
// in it, WITHOUT touching the `current` pointer — that is what "fetch alongside" is.
//
// On a version move, the labs this machine has whose tests did not change come across
// without a download (carryLabs). The ones that changed do not: `sboot test` downloads the
// one it grades.
func materialise(course string, m *specManifest) (spec, error) {
	base, err := courseCacheDir(course)
	if err != nil {
		return spec{}, err
	}
	target := spec{course: course, version: m.Version, dir: filepath.Join(base, m.Version)}

	// A second look: every write below has its own, and no test fails without this one.
	// First of all, so that what is asked below is asked of what will be here: behind a link this
	// version can look whole, and the first write would take it away.
	for _, note := range []string{target.labDir("x"), target.placedPath("x"), target.namedPath("x"), filepath.Join(target.dir, "spec.json")} {
		if err := gate(filepath.Dir(note), dropLinks); err != nil {
			return spec{}, err
		}
	}
	if err := dropLink(filepath.Join(target.dir, "spec.json")); err != nil {
		return spec{}, err
	}

	// TWO BUNDLES, asked for separately, because they change on different clocks and
	// for different reasons: the course's build tooling is per course and rarely
	// moves, the grading engine is per PLATFORM and shared by every course. Fetching
	// them independently means a course whose tooling is already here does not
	// re-download 3 MB of engine, and vice versa. Whole, by digest: a broken one is
	// downloaded again.
	if !target.wholeTooling(m) {
		if err := fetchTooling(target); err != nil {
			return spec{}, fmt.Errorf("cannot fetch the course tooling for %s: %w", course, err)
		}
	}
	if !target.wholeJudge(m) {
		if err := fetchJudge(target, m); err != nil {
			return spec{}, fmt.Errorf("cannot fetch the grading engine for %s: %w", course, err)
		}
	}
	if b, err := json.MarshalIndent(m, "", "  "); err == nil {
		if putFile(filepath.Join(target.dir, "spec.json"), b, 0o644) == nil {
			writeList(target.placedPath(specList), fileSums{"spec.json": sha256hex(b)})
		}
	}

	if prev, ok := cachedSpec(course); ok && prev.version != target.version {
		carryLabs(target, m)
	}
	return target, nil
}

// carryLabs copies into `target` each lab it lacks that another version on this machine holds
// with the digest `m` publishes. Any version, not only the one being left: releases before
// sboot-v0.25.0 compared the digest with lab.toml alone, never matched, and scattered a
// course's labs over the versions they met (G5032). Best effort: a lab not carried is a lab
// to download.
func carryLabs(target spec, m *specManifest) {
	base := filepath.Dir(target.dir)
	for _, v := range dirEntries(base) {
		if v == "work" || v == target.version {
			continue
		}
		from := spec{course: target.course, version: v, dir: filepath.Join(base, v)}
		for _, stage := range from.labsPresent() {
			l := m.lab(stage)
			if l == nil || target.wholeLab(stage) {
				continue
			}
			own, ok := ownFiles(from.labDir(stage), from.placedPath(stage), l.Digest, nil)
			if !ok || own.digest() != l.Digest {
				continue
			}
			if err := placeLab(target, stage, func(dir string) error {
				return syncOwn(from.labDir(stage), spec{dir: dir}.labDir(stage), "", own.paths(), nil)
			}); err != nil {
				debugf("could not carry %s over from spec %s: %v", stage, v, err)
			}
		}
	}
}

// pruneOldSpecs bounds what tidyCourse had to leave, because the platform did not say the labs in
// it can be downloaded again. Spec dirs are small (source + TOML, no build output — that lives in
// work/), so the bound is generous on purpose. A file of hers in a pruned one stays (remover).
const keepSpecVersions = 5

func pruneOldSpecs(course, keep string) {
	base, err := courseCacheDir(course)
	if err != nil || strayed {
		return
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	type row struct {
		name string
		mod  time.Time
	}
	kept := spec{course: course, version: keep, dir: filepath.Join(base, keep)}
	var versions []row
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "work" || e.Name() == keep ||
			!fileExists(filepath.Join(base, e.Name(), "spec.json")) { // only her files are left there (tidyCourse)
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		versions = append(versions, row{e.Name(), info.ModTime()})
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].mod.After(versions[j].mod) })
	if len(versions) < keepSpecVersions {
		return
	}
	work, own := filepath.Join(base, "work"), ""
	if projectHeld != nil {
		own = projectHeld.run
	}
	removal := beginRemoval(work, own)
	if removal == nil {
		return // the next version move does it
	}
	defer removal.release()
	project := ""
	if r, err := findRepo(); err == nil {
		project = r.dir
	}
	g, err := newRemover(course, project)
	if err != nil {
		return
	}
	defer g.root.Close()
	for _, v := range versions[keepSpecVersions-1:] {
		g.removeVersion(kept.sibling(v.name), nil)
	}
}

// ── the lab the learner is on is always here (G5183, G5184) ─────────────────────────
//
// Nothing downloads a course ahead, so the next lab has to come by itself. The platform opens a
// lab only when the one before is Completed on the web, so a submit that passes has nothing to
// ask for yet: every command that talks to the platform brings the lab she is on when it is missing.
// Quiet and best effort: a refusal here (a lab not open yet, a plan) is not what she asked about.

// bringLab downloads one lab's tests if this machine lacks them, the way `sboot test` would, so
// the tests, the tooling and the engine stay one version's.
func bringLab(course, stage string) {
	s, ok := cachedSpec(course)
	if stage == "" || offline() || labAsked[course+"/"+stage] || ok && s.wholeLab(stage) {
		return
	}
	if _, shut := planShut[course][stage]; shut {
		return
	}
	if hostOS == "windows" && wsl2Stops(courseWindowsMode(course, loadState())) {
		return
	}
	if !ok {
		fmt.Fprintf(os.Stderr, "── downloading the tests for %s\n", stage)
	}
	// After the answer she waited for, so a slow line holds the prompt for seconds (G5285), and only
	// once an hour: `sboot test <lab>` waits as long as it takes. With nothing here she is told of
	// the download, and it is a large one.
	n, hour := readRan(course), stage+"@"+strconv.FormatInt(time.Now().Unix()/3600, 10)
	if n.slow == hour {
		return
	}
	defer func(m, d time.Duration) { manifestTimeout, bundleTimeout = m, d }(manifestTimeout, bundleTimeout)
	manifestTimeout, bundleTimeout = 4*time.Second, 4*time.Second
	if !ok {
		bundleTimeout = 20 * time.Second
	}
	if _, err := ensureSpec(course, stage); err != nil {
		debugf("the tests for %s were not brought: %v", stage, err)
		if late := net.Error(nil); errors.As(err, &late) && late.Timeout() {
			n = readRan(course)
			n.slow = hour
			n.write(course)
		}
	}
}

// labAsked holds each lab this process has asked the platform for (prepareSpec): once is enough.
var labAsked = map[string]bool{}

// bundleTimeout bounds one download, manifestTimeout the question before it.
var bundleTimeout, manifestTimeout = 120 * time.Second, 15 * time.Second

// bringsLab is the command after which bringCurrentLab runs (main sets it, exitWith reads it).
var bringsLab string

// bringing is every command that talks to the platform about the account; bare `sboot` is too.
// `sboot run` is not one: it makes no request beyond its own tests (run.go's NEVER list); nor is
// `sboot repo`, which talks to GitHub alone. `sboot explain <lab>` prints a link and asks us nothing,
// so it brings nothing either (platformAnswered); bare, and with --here, it does.
var bringing = map[string]bool{"test": true, "submit": true, "hint": true, "explain": true, "reveal": true,
	"debug": true, "login": true, "whoami": true, "courses": true}

// platformAnswered: the platform said yes to a request of this process. progressAsked: the account's
// progress was read, for this course among others.
var platformAnswered, progressAsked bool

// bringCurrentLab brings the first live lab the account has not Completed. It asks for the
// progress when the command did not, but not after `test`, `submit` or `debug` of a lab by name:
// those run all day and go by what this machine last saw.
func bringCurrentLab(cmd string) {
	r, err := findRepo()
	if err != nil || offline() || !platformAnswered {
		return
	}
	st := loadState()
	if graded := cmd == "test" || cmd == "submit" || cmd == "debug"; !graded && !progressAsked {
		if completionsAsked[r.course] { // and it did not answer: she waited for it once (G5358)
			return
		}
		if _, src, _ := courseProgress(st, r.course); src != "server" {
			return
		}
		saveQuietly(st)
	}
	if st.Sync[r.course] == nil && !progressAsked {
		return
	}
	labs, _, err := manifestLabs(r.course)
	if err != nil {
		return
	}
	for _, l := range labs {
		if l.Live && !st.isVerified(r.course, l.Stage) {
			bringLab(r.course, l.Stage)
			return
		}
	}
}

// ── a plan that ended (P174, P178; decision B216; G5051, G5340) ─────────────────────────────
//
// She keeps her code, not our tests. `test`, `submit`, `run`, `hint` and `debug` stop, before
// anything is built, on a lab the platform says a plan holds shut. ONLY ITS EXPLICIT WORD COUNTS:
// this lab named in the progress answer's `locks`, or a 403 for this lab that carries `lock`, and
// the lock is one this binary knows. No answer, a slow one, an error, an answer without the key, a
// lock it has never heard of: the lab runs, as it does offline.

// planShut is, by course and lab, what the platform said so in this process.
var planShut = map[string]map[string]planLock{}

// courseShut holds each course whose manifest the platform refused for the plan: one with no lab this
// account may have (G5355). It names no lab, so it stops nothing itself; it is asked which.
var courseShut = map[string]bool{}

// labOpen holds each lab the platform let this process have in the same question: its download, or
// a submit's preflight. No need to ask again.
var labOpen = map[string]bool{}

// lockTimeout bounds the question before a run, and the clean-up's after one. The platform has just
// answered with the manifest, so past it this one answer is stuck, and she waits for it on every run.
// Measured: see G5341, G6981.
var lockTimeout = 3 * time.Second

// shuts: the locks an ended plan is. A word added later stops nothing in this binary.
func (l planLock) shuts() bool { return l.StageID != "" && planWord(l.Lock) }

func planWord(lock string) bool { return lock == "plan" || lock == "lapsed" }

func heardLock(course string, l planLock) {
	if !l.shuts() || strayed {
		return
	}
	if planShut[course] == nil {
		planShut[course] = map[string]planLock{}
	}
	planShut[course][l.StageID] = l
}

// heardRefusal is heardLock of a request about one lab that was refused.
func heardRefusal(course, stage string, err error) {
	var ae *apiError
	if errors.As(err, &ae) && ae != nil && ae.status == http.StatusForbidden {
		heardLock(course, planLock{StageID: stage, Lock: ae.lock, Reason: ae.msg})
	}
}

// askLocks asks for the account's progress on this course, once in a process, within lockTimeout,
// and `keep`s what it says of it, as any other command that asks does.
func askLocks(course string, keep bool) {
	if offline() || completionsAsked[course] {
		return
	}
	defer func(d time.Duration) { completionsTimeout = d }(completionsTimeout)
	completionsTimeout = lockTimeout
	d, err := fetchCompletions(course)
	if err != nil {
		debugf("completions fetch skipped (%v)", err)
	} else if keep {
		st := loadState()
		st.mergeSync(course, syncFromAttempts(d, course), d.handle, len(d.attempts) > 0)
		saveQuietly(st)
	}
}

// planStops is the one place the five commands stop on a plan's lock: after the lab's files were
// asked for (`err` is what that said) and before anything is staged, built or run. It has said why.
func planStops(r repo, stage, verb string, err error) bool {
	l, shut := planShut[r.course][stage]
	refused := courseShut[r.course]
	if !shut && !refused && (err != nil || labOpen[r.course+"/"+stage]) {
		return false
	}
	// Asked after a refusal too: whether she completed the lab, and which others are shut.
	if _, answered := fetchedManifest[r.course]; answered || shut || refused {
		askLocks(r.course, verb != "run") // which writes no state (run.go)
	}
	if now, ok := planShut[r.course][stage]; ok {
		l, shut = now, true
	}
	if !shut {
		return false
	}
	done := loadState().isVerified(r.course, stage)
	if d := lastAnswer[r.course]; d != nil {
		_, done = syncFromAttempts(d, r.course).Verified[stage]
	}
	// The product manager's words around the platform's own sentence.
	fmt.Fprintf(os.Stderr, "sboot: `sboot %s` did not run on lab %s.\n", verb, stage)
	if why := serverMessage(l.Reason); why != "" {
		fmt.Fprintf(os.Stderr, "  %s\n", why)
	}
	if done { // the page of one she did not complete is shut too
		fmt.Fprintf(os.Stderr, "  The lab: %s/courses/%s/stages/%s\n", siteURL(), r.course, stage)
	}
	fmt.Fprintf(os.Stderr, "  Your code, not touched: %s\n", fromHome(r.dir))
	return true
}

// fromHome is a path as she would type it.
func fromHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if rel, err := filepath.Rel(home, p); err == nil && filepath.IsLocal(rel) && rel != "." {
		return "~" + string(filepath.Separator) + rel
	}
	return p
}

// clearShut removes our files of the labs a plan holds shut, once the platform said so in this
// process: from every version here and from the build folders, by the one removal there is
// (remover: G5342). What it cannot do now, a run beside it or an open file on Windows, waits for the
// next command that hears it.
func clearShut() {
	for course, shut := range planShut {
		versions := versionsHere(course)
		if offline() || !slices.ContainsFunc(versions, func(v spec) bool {
			return slices.ContainsFunc(v.labsKnown(), func(stage string) bool { _, ok := shut[stage]; return ok })
		}) {
			continue
		}
		g, done := openRemoval(course)
		if g == nil {
			continue
		}
		staged := g.staged()
		// Where one was staged, a build may have used it.
		used := slices.DeleteFunc(slices.Clone(staged), func(run string) bool {
			return !slices.ContainsFunc(dirEntries(g.at(run+"/labs")), func(stage string) bool { _, ok := shut[stage]; return ok })
		})
		var gone []string
		for _, v := range versions {
			for _, stage := range v.labsKnown() {
				if _, ok := shut[stage]; ok && g.removeLab(v, stage, staged) && !slices.Contains(gone, stage) {
					gone = append(gone, stage)
				}
			}
		}
		if len(gone) > 0 {
			for _, run := range used {
				g.clearBuilds(run, versions)
			}
			sort.Strings(gone)
			if len(gone) == 1 {
				fmt.Fprintf(os.Stderr, clearedOneLine, gone[0])
			} else {
				last := len(gone) - 1
				fmt.Fprintf(os.Stderr, clearedLine, strings.Join(gone[:last], ", ")+" and "+gone[last])
			}
		}
		done()
	}
}

// The product manager's words (P174). Hints are not named: they come with the course, not the lab.
const (
	clearedLine = "sboot: removed the tests for %s from this computer: these labs need a plan. Your code was not touched.\n" +
		"  With a plan, they download again by themselves.\n"
	clearedOneLine = "sboot: removed the tests for %s from this computer: this lab needs a plan. Your code was not touched.\n" +
		"  With a plan, they download again by themselves.\n"
)

// clearSignedOut removes the course files of every course, when the sign-in they came with has ended
// (auth.go): by the same removal, so what it cannot prove is ours stays, and so does what `sboot
// reveal` saved. Not while a run goes on: the next command does it.
func clearSignedOut() {
	_, source := resolveToken()
	owed := readSignIn() == signedOut && source == "dev"
	base, err := cacheDir()
	if err != nil || !owed && (!signInEnded || signedInSince()) {
		return
	}
	gone, waits := false, false
	for _, course := range dirEntries(filepath.Join(base, "courses")) {
		if !plainName(course) || len(versionsHere(course)) == 0 {
			continue
		}
		g, done := openRemoval(course)
		if g == nil {
			waits = true
			continue
		}
		gone = g.removeAll(course) || gone
		done()
	}
	if gone {
		if source == "env" { // `sboot login` pairs nothing while the variable is set (G6974)
			fmt.Fprintf(os.Stderr, signedOutTokenLine, tokenUnsetLine())
		} else {
			fmt.Fprint(os.Stderr, signedOutLine)
		}
	}
	if owed && !waits {
		writeSignIn("")
	}
}

// The product manager's words (P178).
const (
	signedOutRemoved = "sboot: this computer is no longer signed in, so sboot removed the course files it had downloaded. Your own projects were not touched.\n"
	signedOutLine    = signedOutRemoved +
		"  To use sboot here again, run `sboot login`: `sboot test` then downloads what it needs.\n"
	// When the sign-in that ended is in SBOOT_TOKEN; %s is tokenUnsetLine.
	signedOutTokenLine = signedOutRemoved +
		"  To use sboot here again, run %s first (and take it out of your shell profile if you put it there), then `sboot login`. After that, `sboot test` downloads what it needs.\n"
)

// removeAll removes every version, and what was staged and built from them. One whose files cannot all
// be told from hers (removeVersion) loses each lab that can, and the tooling and engine when they can.
func (g *remover) removeAll(course string) (gone bool) {
	versions, staged := versionsHere(course), g.staged()
	for _, run := range staged {
		g.clearBuilds(run, versions)
	}
	g.byLab = true
	for _, v := range versions {
		var tools []part
		if m := v.cachedManifest(); m != nil {
			if own, err := v.proven(v.dir, v.placedPath(toolingList), m.Engine.Digest, notTooling); err == nil && own != nil {
				tools = v.toolParts(m, own)
				for _, run := range staged {
					if p := (part{dir: run, own: own}); g.checkAll(g.at(run), p) {
						g.take(p)
					}
				}
			}
			for _, stage := range v.labsKnown() {
				if own, err := v.provenLab(m, stage); err == nil && own != nil {
					for _, p := range g.built(stage, own, staged) {
						if g.checkAll(v.labDir(stage), p) {
							g.take(p)
						}
					}
				}
			}
		}
		if g.removeVersion(v, staged) {
			gone = true
			continue
		}
		for _, stage := range v.labsKnown() {
			gone = g.removeLab(v, stage, staged) || gone
		}
		if tools != nil && v.hasTooling() && g.checkAll(v.dir, tools...) {
			for _, p := range tools {
				gone = g.take(p) || gone
			}
		}
	}
	return gone
}

// versionsHere is every version of a course on this machine, whole or not.
func versionsHere(course string) (out []spec) {
	base, err := courseCacheDir(course)
	if err != nil {
		return nil
	}
	for _, v := range dirEntries(base) {
		if s := (spec{course: course, version: v, dir: filepath.Join(base, v)}); v != "work" && plainName(v) && fileExists(filepath.Join(s.dir, "spec.json")) {
			out = append(out, s)
		}
	}
	return out
}

// openRemoval keeps every run of a course out and opens it for a removal; nil when one goes on.
func openRemoval(course string) (*remover, func()) {
	base, err := courseCacheDir(course)
	if err != nil {
		return nil, nil
	}
	removal := beginRemoval(filepath.Join(base, "work"), "")
	if removal == nil {
		return nil, nil
	}
	project := ""
	if r, err := findRepo(); err == nil {
		project = r.dir
	}
	g, err := newRemover(course, project)
	if err != nil {
		removal.release()
		sayOnce(course, fmt.Sprintf(stoppedLine, base, err))
		return nil, nil
	}
	return g, func() {
		g.root.Close()
		removal.release()
	}
}

// ── two labs stay (decision B209 as P172 made it; G5191, G5192, G5213 to G5216, G5218) ──────
//
// Of a course this machine keeps one version and the tests of two labs: the one she is on, and
// the last other one she ran. The rest goes after a `sboot test` or `sboot submit` that reached
// the platform, and only what the platform's answer in that same command says this account may
// download again: the lab is live in the manifest, Completed, and not among the answer's `locks`
// (what the plan holds shut, which is the same question the lab's download asks). No answer, an
// answer without `locks`, or no network: nothing goes.
//
// Never removed: a lab she has not Completed; her code; what `sboot reveal` saved (work/<key>-reveal);
// any file that is not ours, or that is ours and changed. Those stay where they are.

// tidyAfter is the project whose run ended; exitWith tidies its course, after the current lab came.
var tidyAfter *repo

// ran is <course>/ran: the labs run on this machine, the newest first, two of them; then, when it
// was said once that older labs' tests go, "told"; "asked <day>", the last day the platform's
// answer let nothing go; "slow <lab>@<hour>", when a lab last did not come in time
// (bringLab); and "said <key>" for each line that is said once (sayOnce). A file, so that every released binary takes it for no version.
type ran struct {
	labs  []string
	told  bool
	asked string
	slow  string
	said  []string
}

func ranPath(course string) string {
	dir, err := courseCacheDir(course)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "ran")
}

func readRan(course string) (n ran) {
	b, _ := readPlain(ranPath(course))
	for _, line := range strings.Fields(strings.NewReplacer("asked ", "asked:", "said ", "said:", "slow ", "slow:").Replace(string(b))) {
		if day, ok := strings.CutPrefix(line, "asked:"); ok {
			n.asked = day
		} else if hour, ok := strings.CutPrefix(line, "slow:"); ok {
			n.slow = hour
		} else if key, ok := strings.CutPrefix(line, "said:"); ok {
			n.said = append(n.said, key)
		} else if line == "told" {
			n.told = true
		} else {
			n.labs = append(n.labs, line)
		}
	}
	return n
}

func (n ran) write(course string) {
	out := strings.Join(n.labs, "\n") + "\n"
	if n.told {
		out += "told\n"
	}
	if n.asked != "" {
		out += "asked " + n.asked + "\n"
	}
	if n.slow != "" {
		out += "slow " + n.slow + "\n"
	}
	for _, key := range n.said[max(0, len(n.said)-64):] {
		out += "said " + key + "\n"
	}
	if file := ranPath(course); noteDir(filepath.Dir(file)) == nil {
		_ = putFile(file, []byte(out), 0o644)
	}
}

// sayOnce prints a line about this course on stderr, unless this machine has said it before.
func sayOnce(course, line string) {
	n, key := readRan(course), sha256hex([]byte(line))[:12]
	if slices.Contains(n.said, key) {
		return
	}
	fmt.Fprint(os.Stderr, line)
	n.said = append(n.said, key)
	n.write(course)
}

// noteRan writes down that this lab is being run, once its tests are here: a mistyped name, or a
// lab the platform refused, takes no place.
func noteRan(course, stage string) {
	n := readRan(course)
	if len(n.labs) > 0 && n.labs[0] == stage {
		return
	}
	labs := []string{stage}
	for _, l := range n.labs {
		if l != stage && len(labs) < 2 {
			labs = append(labs, l)
		}
	}
	n.labs = labs
	n.write(course)
}

// tidyCourse removes what the rule above lets go, quietly but for one line the first time. What it
// could not remove, a file another program has open on Windows, waits for the next run.
func tidyCourse(r repo) {
	course := r.course
	m, reached := fetchedManifest[course]
	s, ok := cachedSpec(course)
	if offline() || !reached || !ok || s.version != m.Version {
		return
	}
	base := filepath.Dir(s.dir)
	work := filepath.Join(base, "work")
	sweepPartial(work)

	// What may be too much. The platform is asked only when there is such a thing, and not again
	// the same day when its answer let nothing go.
	n := readRan(course)
	st := loadState()
	var old []spec
	for _, v := range dirEntries(base) {
		if v != "work" && v != s.version && fileExists(filepath.Join(base, v, "spec.json")) {
			old = append(old, s.sibling(v))
		}
	}
	extra := len(old) > 0
	for _, stage := range s.labsKnown() {
		extra = extra || !slices.Contains(n.labs, stage) && (st.Sync[course] == nil || st.isVerified(course, stage))
	}
	if !extra {
		return
	}
	d, today := lastAnswer[course], utcDay()
	if d == nil {
		if n.asked == today {
			return
		}
		// Once in a process and 3 seconds at most: a platform that has just not answered is not
		// asked again (G6981). What is owed waits for the next run that gets an answer.
		askLocks(course, true)
		if d = lastAnswer[course]; d == nil {
			return
		}
		// bringCurrentLab went by what this machine knew before that answer.
		bringLab(course, m.current(syncFromAttempts(d, course).Verified))
	}
	if d.locks == nil {
		return
	}
	// asked: the day an answer let nothing go.
	nothing := func() {
		n.asked = today
		n.write(course)
	}
	completed := syncFromAttempts(d, course).Verified
	shut := map[string]bool{}
	for _, l := range *d.locks {
		shut[l.StageID] = true
	}
	comesBack := func(stage string) bool {
		l := m.lab(stage)
		_, done := completed[stage]
		return l != nil && l.Live && l.Digest != "" && done && !shut[stage]
	}
	keep := s.twoLabs(&m, completed, n.labs)
	goes := func(stage string) bool { return !keep[stage] && comesBack(stage) }
	if !slices.ContainsFunc(s.labsKnown(), goes) && !slices.ContainsFunc(old, func(v spec) bool { return !s.lacks(v, comesBack) }) {
		nothing()
		return
	}

	// Alone on this project, and nothing running on another one: its engine may be an old version's.
	own, err := workDir(course, r.dir)
	if err != nil {
		return
	}
	lock := tryLockRun(own, "tidy")
	if lock == nil {
		return
	}
	defer lock.release()
	removal := beginRemoval(work, own)
	if removal == nil {
		return
	}
	defer removal.release()

	n = readRan(course)
	keep = s.twoLabs(&m, completed, n.labs)
	g, err := newRemover(course, r.dir)
	if err != nil {
		sayOnce(course, fmt.Sprintf(stoppedLine, base, err))
		return
	}
	defer g.root.Close()
	// The copies the runs of this course were staged from, by project, go with what they are copies of.
	staged := g.staged()
	gone := false
	for _, stage := range s.labsKnown() {
		if goes(stage) {
			gone = g.removeLab(s, stage, staged) || gone
		}
	}
	for _, v := range old {
		if !s.lacks(v, comesBack) {
			gone = g.removeVersion(v, staged) || gone
		}
	}

	n = readRan(course) // the removal wrote what it said there
	if gone && !n.told {
		fmt.Fprintln(os.Stderr, "sboot: note: sboot keeps the tests of two labs of each course on your machine: the one you are on and the last other one you ran.\n"+
			"sboot: run an older lab and its tests download again.")
	}
	n.told = n.told || gone
	n.asked = ""
	if !gone {
		nothing()
		return
	}
	n.write(course)
}

// current is the first live lab not Completed, or "".
func (m *specManifest) current(completed map[string]string) string {
	for _, l := range m.Labs {
		if _, done := completed[l.Stage]; l.Live && !done {
			return l.Stage
		}
	}
	return ""
}

// twoLabs is what stays: the first live lab she has not Completed, or when there is none the lab
// she ran last; and the last other one she ran. A machine whose earlier runs were an older
// release's knows no other one: it is the nearest lab before that is here.
func (s spec) twoLabs(m *specManifest, completed map[string]string, ran []string) map[string]bool {
	on, before := m.current(completed), ""
	if on == "" && len(ran) > 0 {
		on = ran[0]
	}
	keep := map[string]bool{on: true}
	for _, stage := range ran {
		if stage != on {
			keep[stage] = true
			return keep
		}
	}
	for _, l := range m.Labs {
		if l.Stage == on {
			break
		}
		if s.wholeLab(l.Stage) {
			before = l.Stage
		}
	}
	keep[before] = true
	return keep
}

// labsKnown is every lab this version has, or has part of: one whose removal was cut short has
// its list still (removeLab).
func (s spec) labsKnown() []string {
	out := s.labsPresent()
	for _, stage := range dirEntries(filepath.Dir(s.placedPath("x"))) {
		if !strings.HasPrefix(stage, ".") && !slices.Contains(out, stage) {
			out = append(out, stage)
		}
	}
	return out
}

// ── what a removal may take ─────────────────────────────────────────────────────────
//
// ONE RULE, wherever this program clears a lab or a version (G5216, G5219): it removes only a file
// it can PROVE is ours and unchanged. Proof is the list written when the file was placed
// (bin/placed), or, for what a release that kept no list placed, that the folder holds exactly the
// tree the version's manifest publishes the digest of; and in both cases that the file still has
// that content when it is removed. Everything else stays where it is and is named once: a file of
// hers, one of ours she changed, a link, an empty folder. A folder goes only when it is empty.
// Where neither proof is there for a part of a version, nothing of that version goes.
//
// AND IT STAYS IN THE COURSE'S FOLDER (G5220). Every path a removal will touch is looked at before
// the first file goes: it is one this program would write, it is
// neither inside a project of hers nor above one. One that is not stops the removal of that lab or
// version, with one line, and nothing of it goes. A link on the way is removed (dropLink), and with it goes nothing of what it
// leads to. The data folder itself may be a link (a cache on
// another disk): it is resolved once. The files are then removed through an os.Root, which refuses
// to leave the folder whatever changes meanwhile.

// remover takes files out of one course's data folder. Paths are slash paths from there.
type remover struct {
	course string
	base   string // the course's folder, with no link in it
	root   *os.Root
	hers   []string         // her projects
	apart  map[string]error // by folder: whether it is inside or above one of them
	byLab  bool             // a version that cannot go whole goes lab by lab, and it is said there
}

func newRemover(course string, project string) (*remover, error) {
	base, err := cacheDir()
	if err == nil {
		base, err = filepath.Abs(base)
	}
	if err == nil {
		base, err = filepath.EvalSymlinks(base)
	}
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"courses", course} {
		base = filepath.Join(base, name)
		if st, err := os.Lstat(base); err != nil || !st.IsDir() || name != filepath.Base(base) {
			return nil, errNotPlain(base)
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	g := &remover{course: course, base: base, root: root, hers: []string{project}, apart: map[string]error{}}
	for _, w := range loadState().Workspaces {
		if w != nil {
			g.hers = append(g.hers, w.Path, w.Previous)
		}
	}
	g.hers = slices.DeleteFunc(g.hers, func(project string) bool { return project == "" })
	return g, nil
}

// at is where such a path is.
func (g *remover) at(rel string) string { return filepath.Join(g.base, filepath.FromSlash(rel)) }

// staged is the staging root of each project of this course, and those of `sboot run`.
func (g *remover) staged() (out []string) {
	for _, name := range dirEntries(g.at("work")) {
		if stagedName.MatchString(name) && isDir(g.at("work/"+name)) {
			out = append(out, "work/"+name)
		}
	}
	return out
}

// check reports why a removal may not touch this file. `do` as in gate: checkAll removes a link in the
// way; after it, one is an error.
func (g *remover) check(rel string, do int) error {
	if err := aPath(rel); err != nil {
		return err
	}
	for i, c := range rel {
		if c != '/' {
			continue
		}
		p := filepath.Join(g.base, filepath.FromSlash(rel[:i]))
		if do&dropLinks != 0 {
			var way *errInTheWay
			if err := dropLink(p); errors.As(err, &way) {
				return fmt.Errorf("'%s' is a link, and sboot could not remove it (%v)", p, bare(way.err))
			}
		}
		st, err := g.root.Lstat(rel[:i])
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return errNotPlain(p)
		}
	}
	dir := path.Dir(rel)
	err, known := g.apart[dir]
	if !known {
		for _, project := range g.hers {
			if at := filepath.Join(g.base, filepath.FromSlash(dir)); within(at, project) || within(project, at) {
				err = fmt.Errorf("your project '%s' is in the same place", project)
			}
		}
		g.apart[dir] = err
	}
	return err
}

// aPath: a row of a list that this program could have written.
func aPath(rel string) error {
	file := filepath.FromSlash(rel)
	if path.Clean(rel) != rel || filepath.Clean(file) != file || !filepath.IsLocal(file) ||
		strings.ContainsFunc(rel, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' }) {
		return errNotAPath(rel)
	}
	return nil
}

// within reports whether p is this folder or in it, whatever the two are called.
func within(p, dir string) bool {
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	for {
		if st, err := os.Stat(p); err == nil && os.SameFile(st, want) {
			return true
		}
		up := filepath.Dir(p)
		if up == p {
			return false
		}
		p = up
	}
}

// checkAll is check of every file of these parts, the names first. The error is said once; what it is
// about stays.
func (g *remover) checkAll(dir string, parts ...part) bool {
	for _, p := range parts {
		for _, name := range p.own.sorted() {
			if err := aPath(p.dir + "/" + name); err != nil {
				return g.stopped(dir, err)
			}
		}
	}
	for _, p := range parts {
		for _, name := range p.own.sorted() {
			if err := g.check(p.dir+"/"+name, dropLinks); err != nil {
				return g.stopped(dir, err)
			}
		}
	}
	return true
}

func (g *remover) stopped(dir string, err error) bool {
	sayOnce(g.course, fmt.Sprintf(stoppedLine, dir, err))
	return false
}

// part is one folder and the files of ours in it; `first` goes before the others.
type part struct {
	dir   string
	own   fileSums
	first string
}

// stagedName is a staging root of ours: a repoKey, or that and "-run" (runWorkDir).
var stagedName = regexp.MustCompile(`^[0-9a-f]{12}(-run)?$`)

// take removes each of these files that is still as it was placed, and the folders that leaves
// empty. False when one could not be removed (on Windows, one another program has open).
func (g *remover) take(p part) bool {
	all := true
	for i, name := range append([]string{p.first}, p.own.sorted()...) {
		rel := p.dir + "/" + name
		st, err := g.root.Lstat(rel)
		if err != nil || !st.Mode().IsRegular() || g.check(rel, 0) != nil || p.own[name] == "" || g.sum(rel) != p.own[name] {
			continue // gone, or hers; no digest to compare with is no proof (G5333)
		}
		if err := g.root.Remove(rel); err != nil {
			debugf("could not remove %s (%v): the next run tries again", rel, err)
			if i == 0 {
				return false
			}
			all = false
		}
	}
	var dirs []string
	for d := range p.own.paths() {
		if p.own[d] == "" {
			dirs = append(dirs, p.dir+"/"+d)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs))) // a folder after what it holds
	for _, d := range append(dirs, p.dir) {
		g.rmdir(d)
	}
	return all
}

func (g *remover) sum(rel string) string {
	f, err := g.root.Open(rel)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return sha256hex(b)
}

// rmdir removes a folder that is empty, and never a link to one.
func (g *remover) rmdir(rel string) {
	if st, err := g.root.Lstat(rel); err == nil && st.IsDir() && g.check(rel, 0) == nil {
		_ = g.root.Remove(rel) // fails on one that holds something
	}
}

// proven is the files of ours in a folder of this version: those on the list, or, when there is
// none, the tree with the published digest, whose list is then written, so that a removal cut
// short goes on from it. nil: they cannot be told from hers. An error: the list is not ours.
func (s spec) proven(dir, list, published string, skip map[string]bool) (fileSums, error) {
	own, err := parseList(list)
	if own == nil && err == nil && published != "" {
		if own = sumFiles(dir, func(rel string) bool { return skip[rel] }).matching(published); own != nil {
			writeList(list, own)
		}
	}
	return own, err
}

func (s spec) provenLab(m *specManifest, stage string) (fileSums, error) {
	published := ""
	if l := m.lab(stage); l != nil {
		published = l.Digest
	}
	return s.proven(s.labDir(stage), s.placedPath(stage), published, nil)
}

// The product manager's words (G5338), each said once.
const (
	stoppedLine = "sboot: note: sboot was clearing course files it no longer needs from '%s', and stopped before removing any: %v.\n" +
		"sboot: your project and your result are not affected.\n"
	untouchedLine = "sboot: note: sboot does not need the course files in '%s' now, but left them all there: it could not tell whether each one is the course's own, unchanged.\n" +
		"sboot: nothing is wrong. If one is yours, move it to a folder of your own.\n"
	leftLine = "sboot: note: sboot removed course files it no longer needs from '%s'. It left these, which did not come with the course or were changed since: %s\n" +
		"sboot: sboot does not use them. To keep one, move it to a folder of your own.\n"
)

// removeLab removes one lab's own files from this version, its lab.toml first: from that moment
// the lab is not here (hasLab), so a run beside this one or after a kill downloads it whole. The
// list goes last, and is what finishes a removal that was cut short.
func (g *remover) removeLab(s spec, stage string, staged []string) bool {
	m := s.cachedManifest()
	if m == nil {
		return false
	}
	dir := s.labDir(stage)
	own, err := s.provenLab(m, stage)
	if err != nil {
		return g.stopped(dir, err)
	}
	if own == nil {
		sayOnce(g.course, fmt.Sprintf(untouchedLine, dir))
		return false
	}
	built := g.built(stage, own, staged)
	if !g.checkAll(dir, append(append(s.labParts(stage, own, staged), built...), s.noteFiles(stage))...) {
		return false
	}
	for _, p := range built {
		g.take(p) // before the copy it is in, whose folders it leaves empty
	}
	if !g.takeLab(s, stage, own, staged) {
		return false
	}
	if names := s.unsaid(stage, namesLeft(dir, own.paths(), nil)); len(names) > 0 {
		sayOnce(g.course, fmt.Sprintf(leftLine, dir, someOf(names)))
		s.say(stage, names)
	}
	kinds := []string{"placed", "named"}
	if _, err := os.Lstat(dir); err == nil {
		kinds = kinds[:1] // what was named stays named
	}
	g.takeNotes(s, stage, kinds...)
	return true
}

// takeLab removes the lab, and its copies in the staging roots.
func (g *remover) takeLab(s spec, stage string, own fileSums, staged []string) bool {
	parts := s.labParts(stage, own, staged)
	all := g.take(parts[0])
	for _, p := range parts[1:] {
		g.take(p)
	}
	return all
}

// buildFolder: a folder a build writes in, in a staging root and below a lab's folder there: build,
// target, or one a check names for itself (lint-target).
func buildFolder(name string) bool {
	return name == "build" || name == "target" || strings.HasSuffix(name, "-target")
}

// built is what builds of one lab left in the staging roots: the test programs below the lab's own
// folder, and at the root the images with its number (ktest-05.img, run-05.img). A build keeps no
// list, so the proof here is the place: these roots are sboot's, and only a build writes there. The
// digest is the file's own a moment ago, and take holds it to that. What a link leads to is not looked at.
func (g *remover) built(stage string, own fileSums, staged []string) (parts []part) {
	image := regexp.MustCompile(`^[a-z]+-` + regexp.QuoteMeta(labNumber(stage)) + `\.img(\.tmp)?$`)
	for _, run := range staged {
		dir := run + "/labs/" + stage
		parts = append(parts, part{dir: dir, own: sumFiles(g.at(dir), nil).without(func(p string) bool {
			return own[p] != "" || !slices.ContainsFunc(strings.Split(path.Dir(p), "/"), buildFolder) &&
				(path.Base(p) != "Cargo.lock" || own[path.Join(path.Dir(p), "Cargo.toml")] == "") // cargo's, beside a Cargo.toml of ours
		})}, g.rootFiles(run, image.MatchString))
	}
	return parts
}

// rootFiles is the files of a staging root itself that have such a name.
func (g *remover) rootFiles(run string, named func(string) bool) part {
	p := part{dir: run, own: fileSums{}}
	for _, name := range dirEntries(g.at(run)) {
		if st, err := os.Lstat(filepath.Join(g.at(run), name)); err == nil && st.Mode().IsRegular() && named(name) {
			p.own[name] = g.sum(run + "/" + name)
		}
	}
	return p
}

// clearBuilds removes what a course's builds left in one staging root, a kernel with our test
// programs in it among it, and our link to her project: the link, never what it leads to. A build
// folder that is a link of hers stays, and what is behind it (B218's exception).
func (g *remover) clearBuilds(run string, versions []spec) {
	artifacts := map[string]bool{}
	for _, v := range versions {
		if m := v.cachedManifest(); m != nil {
			artifacts[m.Grader.Artifact] = true
		}
	}
	parts := []part{g.rootFiles(run, func(name string) bool { return artifacts[name] })}
	for _, name := range dirEntries(g.at(run)) {
		if st, err := g.root.Lstat(run + "/" + name); err == nil && st.IsDir() && buildFolder(name) {
			parts = append(parts, part{dir: run + "/" + name, own: sumFiles(g.at(run+"/"+name), nil)})
		}
	}
	if !g.checkAll(g.at(run), parts...) {
		return
	}
	for _, p := range parts {
		g.take(p)
	}
	// linkOSTree's, by name; a copy it made where links do not work is her code, and stays.
	if st, err := g.root.Lstat(run + "/os"); err == nil && st.Mode()&os.ModeSymlink != 0 && g.check(run+"/os", 0) == nil {
		_ = g.root.Remove(run + "/os")
	}
	g.rmdir(run)
}

// labParts is the lab, and then its copies in the staging roots.
func (s spec) labParts(stage string, own fileSums, staged []string) []part {
	parts := []part{{s.version + "/labs/" + stage, own, "lab.toml"}}
	for _, run := range staged {
		parts = append(parts, part{run + "/labs/" + stage, own, "lab.toml"})
	}
	return parts
}

// noteFiles is where they are: a removal touches these too.
func (s spec) noteFiles(stage string) part {
	own := fileSums{}
	for _, kind := range noteKinds {
		own[kind+"/"+stage] = "note"
	}
	return part{dir: s.version + "/" + judgeDir, own: own}
}

var noteKinds = []string{"placed", "named"}

// takeNotes removes this program's own notes about one stage; each is sealed (writeSealed).
func (g *remover) takeNotes(s spec, stage string, kinds ...string) {
	for _, kind := range kinds {
		rel := s.version + "/" + judgeDir + "/" + kind + "/" + stage
		if st, err := g.root.Lstat(rel); err == nil && st.Mode().IsRegular() && readSealed(filepath.Join(s.dir, judgeDir, kind, stage)) != "" {
			_ = g.root.Remove(rel)
		}
	}
}

// lacks reports whether `v` holds a lab this version has not and the platform would not send
// again: she has not Completed it, or her plan does not open it. Then the whole of it stays.
func (s spec) lacks(v spec, comesBack func(string) bool) bool {
	m := v.cachedManifest()
	for _, stage := range v.labsPresent() {
		if m != nil && m.lab(stage) != nil && !s.wholeLab(stage) && !comesBack(stage) {
			return true
		}
	}
	return false
}

// removeVersion removes what is ours of a version that is not the current one: its labs, its
// tooling, its engine, this program's notes, and spec.json last, without which nothing here is a
// version any more (tidyCourse, pruneOldSpecs).
func (g *remover) removeVersion(v spec, staged []string) bool {
	m := v.cachedManifest()
	untouched := func() bool {
		if g.byLab {
			return false
		}
		sayOnce(g.course, fmt.Sprintf(untouchedLine, v.dir))
		return false
	}
	spec := readList(v.placedPath(specList))
	if spec == nil && writtenBySboot(filepath.Join(v.dir, "spec.json")) {
		spec = fileSums{"spec.json": g.sum(v.version + "/spec.json")}
	}
	if m == nil || m.Version != v.version || spec["spec.json"] == "" || g.sum(v.version+"/spec.json") != spec["spec.json"] {
		return untouched() // its digests prove nothing
	}
	stages := v.labsKnown()
	for _, name := range dirEntries(v.labsDir()) {
		if !slices.Contains(stages, name) {
			stages = append(stages, name) // half a lab, from a download cut short
		}
	}
	stages = slices.DeleteFunc(stages, func(stage string) bool { return m.lab(stage) == nil }) // a folder of hers
	labs := map[string]fileSums{}
	parts := []part{v.noteFiles(toolingList), v.noteFiles(engineList), {v.version, fileSums{"spec.json": ""}, "spec.json"}}
	for _, stage := range stages {
		own, err := v.provenLab(m, stage)
		if err != nil {
			return g.stopped(v.dir, err)
		}
		if labs[stage] = own; own == nil {
			return untouched()
		}
		parts = append(append(parts, v.labParts(stage, own, staged)...), v.noteFiles(stage))
	}
	tooling, err := v.proven(v.dir, v.placedPath(toolingList), m.Engine.Digest, notTooling)
	if err != nil {
		return g.stopped(v.dir, err)
	}
	if tooling == nil && v.hasTooling() {
		return untouched()
	}
	rest := v.toolParts(m, tooling)

	if !g.checkAll(v.dir, append(parts, rest...)...) {
		return false
	}

	all := true
	for _, stage := range stages {
		all = g.takeLab(v, stage, labs[stage], staged) && all
	}
	for _, p := range rest {
		all = g.take(p) && all
	}
	if !all {
		return false
	}
	g.rmdir(v.version + "/labs")
	// What is hers, but not what was named already. Read before the notes that say so go.
	ours := pathSet{"labs": true, judgeDir: true}
	ours.add("", tooling)
	var said []string
	for _, stage := range stages {
		ours.add("labs/"+stage, labs[stage])
		for _, name := range strings.Split(readSealed(v.namedPath(stage)), "\n") {
			said = append(said, "labs/"+stage+"/"+name)
		}
	}
	for _, l := range append(slices.Clip(m.Labs), specLab{Stage: toolingList}, specLab{Stage: specList}, specLab{Stage: engineList}) {
		g.takeNotes(v, l.Stage, noteKinds...)
	}
	dropTemps(v.dir)
	for _, kind := range noteKinds {
		dropTemps(filepath.Join(v.dir, judgeDir, kind))
		ours[judgeDir+"/"+kind] = true
		g.rmdir(v.version + "/" + judgeDir + "/" + kind)
	}
	g.rmdir(v.version + "/" + judgeDir)
	names := slices.DeleteFunc(namesLeft(v.dir, ours, func(rel string) bool { return rel == "spec.json" }),
		func(name string) bool { return slices.Contains(said, name) })
	if len(names) > 0 {
		sayOnce(g.course, fmt.Sprintf(leftLine, v.dir, someOf(names)))
	}
	return g.take(part{v.version, spec, "spec.json"})
}

// toolParts is a version's build tooling and its engine.
func (v spec) toolParts(m *specManifest, tooling fileSums) []part {
	engine := readList(v.placedPath(engineList))
	if engine == nil {
		engine = fileSums{engineMarker: engineLicense}
	}
	engine[judgeName+exeSuffix()] = m.Judge.Platforms[platformKey()].Digest
	return []part{
		{v.version, tooling, engineMarker},
		{v.version + "/" + judgeDir, engine, judgeName + exeSuffix()},
	}
}

// engineLicense is the sha256 of the LICENSE every engine bundle up to sboot-v0.24.0's has beside the
// engine (scripts/build-engine.sh), whose digest no manifest carries: the proof where there is no list.
const engineLicense = "bf8bd07119d8ef6fb1362aadea42b6646fd503a543548cc59bf11c97fe76f670"

// writtenBySboot is the proof for a spec.json that an older release wrote, which kept no list: it
// is in the form this program writes, field for field.
func writtenBySboot(file string) bool {
	b, err := readPlain(file)
	if err != nil {
		return false
	}
	var line, form bytes.Buffer
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(new(specManifest)) == nil && json.Compact(&line, b) == nil && json.Indent(&form, line.Bytes(), "", "  ") == nil &&
		bytes.Equal(form.Bytes(), b)
}

// namesLeft lists what is in a folder, by path from it. It looks into the folders of `ours`; one of
// hers is one name. `skip`, when not nil, says which paths not to list.
func namesLeft(dir string, ours pathSet, skip func(rel string) bool) []string {
	var names []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		rel, relErr := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if err != nil || relErr != nil || rel == "." {
			return nil
		}
		if d.IsDir() && ours[rel] {
			return nil
		}
		if skip != nil && skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := rel
		if d.IsDir() {
			name += "/"
		}
		if q := strconv.Quote(name); q != `"`+name+`"` {
			name = q
		}
		names = append(names, name)
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return names
}

// bin/named/<stage> keeps which files in a lab's folder were named to her: each is named once.

func (s spec) namedPath(stage string) string {
	return filepath.Join(s.dir, judgeDir, "named", stage)
}

func (s spec) unsaid(stage string, names []string) []string {
	said := strings.Split(readSealed(s.namedPath(stage)), "\n")
	return slices.DeleteFunc(names, func(name string) bool { return slices.Contains(said, name) })
}

func (s spec) say(stage string, names []string) {
	writeSealed(s.namedPath(stage), readSealed(s.namedPath(stage))+strings.Join(names, "\n")+"\n")
}

// nameExtras says once which files in a lab's folder are not the course's: they stay where they
// are, and no build or grade sees them (G5052). bin/named/<stage> keeps what was said. What an
// editor or a file manager leaves is not worth a word.
func nameExtras(s spec, stage string) {
	own, ok := s.labFiles(stage)
	if !ok {
		return
	}
	dir := s.labDir(stage)
	names := s.unsaid(stage, namesLeft(dir, own.paths(), func(rel string) bool { return own[rel] != "" || leftover(path.Base(rel)) }))
	if len(names) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "sboot: these are in the folder of %s's tests, but are not from the course: %s\n"+
		"sboot: sboot does not use them. To keep one, move it to a folder of your own. The folder is '%s'.\n", stage, someOf(names), dir)
	s.say(stage, names)
}

// ── the staging root: how the grader sees one repo plus one spec ─────────────────
//
// The course's build runs with this root as its working directory: it builds `os/`
// into the artifact course.yaml names, and the CLI reads <root>/labs/<NN>/lab.toml from
// the same place. So the build tooling, the tests and the learner's `os/` have to appear
// under one root — which is exactly the problem the server-side grading worker used
// to solve by staging OUR xtask + .cargo + rust-toolchain.toml into a scratch dir,
// dropping the learner's os/ on top, and judging with --os <dir>. That worker is
// gone (nothing of ours builds anything now), but the model it established is what
// the client still uses:
//
//	<cache>/courses/<course>/work/<repo-key>/
//	├── xtask/ labs/ .cargo/ rust-toolchain.toml   ← synced from the spec, if present
//	├── os -> <repo>/os                            ← symlink to their live tree
//	└── build/                                     ← disk.img and friends
//
// Each staged item is optional, and for kernel-in-c all of them but `labs/` are absent: its
// build is `make -C os`, whose artifact lands in `os/build/` inside the learner's own
// tree. Same root, same symlink, no Rust.
//
// `os` is a SYMLINK rather than a copy for two reasons: the learner's edits are
// picked up with no copy step (so `sboot test` cannot ever grade a stale snapshot),
// and cargo's target dirs land inside their repo where `.gitignore` already covers
// them, which keeps rebuilds incremental. Where symlinks are unavailable (Windows
// without developer mode) it degrades to a copy: correct, just slower.
//
// It is keyed by repo path so two repos on one machine — a second attempt, a
// colleague's clone — never share a build directory.

// dirEntries lists a directory's immediate children by name, sorted, or nothing at
// all if it cannot be read. Sorted because staging order should not depend on the
// filesystem: an error is easier to reproduce when the sequence is the same twice.
func dirEntries(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func repoKey(repoDir string) string {
	sum := sha256.Sum256([]byte(repoDir))
	return hex.EncodeToString(sum[:])[:12]
}

func sha256hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// workDir is where a given repo's builds happen for a given course.
func workDir(course, repoDir string) (string, error) {
	base, err := courseCacheDir(course)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "work", repoKey(repoDir)), nil
}

// stageRun prepares the staging root and returns it.
func stageRun(s spec, r repo) (string, error) {
	run, err := workDir(s.course, r.dir)
	if err != nil {
		return "", err
	}
	return stageRunAt(s, r, run)
}

// stageRunAt is stageRun into a root the caller names: `sboot run` stages its own,
// beside the test's (run.go runWorkDir).
func stageRunAt(s spec, r repo, run string) (string, error) {
	ignoreOwnFolders(r.dir)
	if err := ownDir(run); err != nil {
		return "", err
	}
	dropTemps(run)

	// Sync our side. Content-compared rather than blindly copied: an unchanged
	// xtask/src must keep its mtime, or every practice run would recompile it. That
	// is also why the spec's target/ is NOT here — build output belongs to the run,
	// not to the spec.
	//
	// ── STAGED BY DEFAULT, SKIPPED BY NAME (inverted 2026-08-02) ────────────────
	// This used to be a fixed list of four names — `xtask`, `labs`, `.cargo`,
	// `rust-toolchain.toml` — which meant anything a spec bundle grew afterwards was
	// SILENTLY not staged. Silently is the whole problem: the build then runs in a
	// root missing a file it was promised, and what a learner sees is a wrong grade
	// rather than an error. A released binary cannot be taught a fifth name, so the
	// list could only ever have been right about the past.
	//
	// So the default is now "stage it", and the exceptions are named and few:
	//
	//	spec.json  our own bookkeeping about the version — not build input
	//	LICENSE    ditto, and it belongs beside the tests rather than in a build root
	//	bin/       the grading engine, 3 MB, exec'd where it lies (judgePath); copying
	//	           it per repo would buy nothing and cost a copy on every run
	//
	// And, since G5052, whatever is not ours: a stray `.cargo/config` or Cargo.toml would
	// change the build. What an older binary staged of it goes.
	own := s.ownPaths()
	staged := map[string]bool{}
	for _, e := range dirEntries(s.dir) {
		switch e {
		case "spec.json", engineMarker, judgeDir:
			continue
		}
		if !own.has(e) {
			if !generatedDirs[e] && e != "os" {
				_ = discard(filepath.Join(run, e))
			}
			continue
		}
		staged[e] = true
		if err := syncOwn(filepath.Join(s.dir, e), filepath.Join(run, e), e, own, nil); err != nil {
			return "", fmt.Errorf("stage %s: %w", e, err)
		}
	}

	if err := pruneStagingRoot(run, staged); err != nil {
		return "", err
	}
	if err := linkOSTree(r.osDir(), linkTarget(r), filepath.Join(run, "os"), r.copied); err != nil {
		return "", err
	}
	return run, nil
}

// pruneStagingRoot removes every top-level DIRECTORY of the staging root that the
// spec did not put there — and that is a grading rule, not tidiness.
//
// ── WHAT IT CLOSES (2026-09-06, RB-2) ──────────────────────────────────────────
//
// syncTree prunes WITHIN each tree it syncs, so a lab the spec dropped disappears.
// Nothing pruned the root itself, and the root is persistent: `workDir` is
// <cache>/courses/<id>/work/<repoKey>, reused for every run of every lab of that
// course. So a directory created by a RUN rather than by the spec — cargo's
// `--target-dir`, most of all — outlived every later invocation.
//
// That is a freshness oracle, and rust-for-beginners' lint run is graded on
// freshness. Its `[[run]]` is `cargo clippy --target-dir lint-target …`, chosen so
// that aging the timestamps under the learner's own `target/` cannot make the lint
// look up to date. With `lint-target` surviving across runs, aging one source file
// to 2017 did exactly that on the SECOND invocation in a work dir: cargo printed
// `Finished dev profile … in 0.00s`, exited 0, and clippy never ran — while the
// NEXT lab's own checks target dir, which had never existed, compiled the aged
// payload for real. Measured: 18/18 on a hollow lab 04 with `std::process::exit`
// in a graded module and the lint green.
//
// The cost is one clippy pass over a dependency-free library per run, which is
// what the rule is worth: a lint that can be made stale is not a gate.
//
// DIRECTORIES ONLY, and links, which a build would write through; and generated names are kept. `target/` and `build/` are where
// the course's real build output lives (os-rust writes `build/disk.img` at this
// root), and deleting them would turn every practice run into a full rebuild —
// which is the reason `generatedDirs` exists at all. Files are left alone: a
// course whose artifact is a bare `os2.iso` at the root writes one here, and the
// build that follows overwrites it in the same run.
//
// Nothing else is kept. The sealed grading build copies this root less the learner's tree
// and those same generated directories (grader/sealedbuild.go sealedRootSkip), so a folder
// excused here could be compiled into a grade (G5079). What must outlive a run without being
// part of one goes beside the root: `sboot run`'s own (run.go runWorkDir) and what `sboot
// reveal` saved (reveal.go revealWorkDir).
func pruneStagingRoot(run string, staged map[string]bool) error {
	for _, e := range dirEntries(run) {
		if staged[e] || generatedDirs[e] || e == "os" {
			continue
		}
		p := filepath.Join(run, e)
		st, err := os.Lstat(p)
		if err != nil || !st.IsDir() && !isLink(st.Mode()) {
			continue
		}
		if err := discard(p); err != nil {
			return fmt.Errorf("prune %s: %w", e, err)
		}
		debugf("pruned %s from the staging root — the spec did not put it there", e)
	}
	return nil
}

// linkOSTree points <run>/os at the learner's real source tree.
//
// The STAGED name stays `os` whatever the course calls the learner's directory, which
// is what keeps every course's `grader.build` (`--manifest-path os/Cargo.toml`) valid
// after the per-course tree name landed 2026-08-18.
//
// The link leads to `to` (linkTarget), which is `src` but for a junction.
func linkOSTree(src, to, dst string, copied map[string][sha256.Size]byte) error {
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return fmt.Errorf("no %s/ tree at %s — is this the right directory?", filepath.Base(src), src)
	}
	if cur, err := os.Readlink(dst); err == nil {
		at, err := os.Stat(dst)
		st, srcErr := os.Stat(src)
		switch {
		case cur == to:
			return nil
		case to != src:
			// The link sboot 0.24.0 made leads to the junction, so to the same folder: it goes all the
			// same, and nothing is said, for it is ours.
			if err := os.Remove(dst); err != nil {
				return err
			}
		case err == nil && srcErr == nil && os.SameFile(at, st):
			return nil
		default:
			if err := dropLink(dst); err != nil {
				return err
			}
		}
	} else if st, err := os.Lstat(dst); err == nil && st.IsDir() {
		// A previous run made a copy. What it built there is thrown away only for a link, so
		// whether one can be made now is tried beside it.
		beside := dst + ".link"
		if makeLink(to, beside) != nil {
			return copyOSTree(src, dst, copied)
		}
		if err := os.RemoveAll(dst); err != nil {
			return errors.Join(err, os.Remove(beside))
		}
		return os.Rename(beside, dst)
	} else if err == nil {
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	if err := makeLink(to, dst); err == nil {
		return nil
	}
	return copyOSTree(src, dst, copied)
}

// evalLinks is filepath.EvalSymlinks; a test makes one that stops at her folder, as it does on
// Windows when that is a junction.
var evalLinks = filepath.EvalSymlinks

// linkTarget is where <run>/os leads: her source folder, as it stands in her project. But if that is
// a Windows junction, the folder behind it (G7168): the engine reads her files from where
// EvalSymlinks ends, which goes through a symbolic link and stops at a junction, and a walk does not
// enter one. The folder is treeRoot's, so what is built and read is what `sboot submit` packs.
//
// The junction itself still, as in 0.24.0, when it leads to more than her code (tooWide, which
// `sboot submit` refuses and `sboot test` does not: the engine is not sent through her home folder),
// to a volume with no letter, or to another link.
func linkTarget(r repo) string {
	src := r.osDir()
	at, evalErr := evalLinks(src)
	if evalErr != nil {
		at = src // a junction above it, say
	}
	st, err := os.Lstat(at)
	if err != nil || !isLink(st.Mode()) || evalErr != nil && st.Mode()&os.ModeSymlink != 0 || tooWide(r) {
		return src
	}
	to := treeRoot(src)
	if st, err := os.Lstat(to); err != nil || !st.IsDir() || strings.HasPrefix(to, `\\?\`) {
		return src
	}
	return to
}

// copyOSTree is for filesystems and OSes without usable symlinks: dst becomes a copy of her folder,
// less what she built in it (G7170). Her target/ would arrive after her sources, so newer than
// them, and cargo would call it fresh and test the code it was built from.
//
// What cargo builds in the copy goes to the copy's own target/, which lives on from run to run, so
// that only her crates are compiled again. Every file of hers is written anew each time, so it is
// newer than any build there, by the disk's clock: cargo takes an old build for hers only within one
// step of that clock, or when it was set back. ownTarget is written anew after her files, so its time is
// this copy's: older than the copy before it, the clock was set back, and what was built goes. (Not
// seen: a clock set back to a moment after that copy, and before the last build in it began.)
//
// An older sboot left a copy of her target/ in that place. It has no ownTarget in it, and goes, once;
// so does one whose ownTarget could not be written. Below `dst` alone, and os.RemoveAll follows no
// link: nothing of her project is removed.
//
// `copied`, when it is not nil, gets the sum of each source file as the copy got it, under HER name and
// chosen as sourceSums chooses: two names of hers can be one file on the copy's disk (G8021).
func copyOSTree(src, dst string, copied map[string][sha256.Size]byte) error {
	debugf("symlinks unavailable; copying os/ into the staging dir instead")
	if err := ownDir(dst); err != nil {
		return err
	}
	target := filepath.Join(dst, "target")
	mark := filepath.Join(target, ownTarget)
	entries, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	var last time.Time // of the copy before this one
	for _, e := range entries {
		if e.Name() == "target" && e.IsDir() {
			if st, err := os.Lstat(mark); err == nil && st.Mode().IsRegular() {
				last = markTime(st)
				continue
			}
		}
		if err := os.RemoveAll(filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	if err := syncOwn(src, dst, "", nil, copied); err != nil {
		return err
	}
	for {
		if err := ownDir(target); err != nil {
			return err
		}
		_ = os.Remove(mark) // putFile leaves one that is there as it is
		if err := putFile(mark, []byte("sboot: what is built here is built from the copy beside it.\n"), 0o644); err != nil {
			return err
		}
		st, err := os.Lstat(mark)
		if err != nil || !markTime(st).Before(last) { // the same time is two runs in one step of the clock
			return err
		}
		// The clock was set back: what is built there is newer than her files.
		_ = os.Remove(mark) // first: a run killed in the removal leaves no mark, and the next one starts over
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		last = time.Time{}
	}
}

// ownTarget is the file that says a copy's target/ was never hers, and when the copy was made.
const ownTarget = ".sboot-copy"

// markTime is that time; a test gives the disk's clock long steps with it.
var markTime = os.FileInfo.ModTime

// copyHerTarget is "" in every sboot. A test links one with it set, which has G7170 again, to show
// that the case it tests is real on the machine it runs on.
var copyHerTarget string

// herBuild: this entry of her folder is what she built in it, or git's, and no source. A target/ is
// that at the top and beside a Cargo.toml, where cargo puts it; src/target/ may be a module of hers,
// and out/ and build/ too, so those are copied, as a link to her folder has them. (The upload leaves
// out every target/, neverPacked.)
func herBuild(rel, name string, beside []os.DirEntry) bool {
	if name == "target" && copyHerTarget == "" {
		return rel == "" || slices.ContainsFunc(beside, func(e os.DirEntry) bool { return e.Name() == "Cargo.toml" })
	}
	return name == ".git"
}

// generated names syncTree must never delete: they are build output, not content, and
// they are what keeps a rebuild incremental instead of a full recompile of the grader.
var generatedDirs = map[string]bool{"target": true, "build": true, ".git": true}

// stagedPath is where a staged file goes; a test makes the disk there take two names for one.
var stagedPath = filepath.Join

// syncTree makes dst LOOK LIKE src: it writes only files whose content differs (so an
// unchanged xtask/src keeps its mtime and cargo does not recompile the grader on every
// practice run) and removes anything src no longer has.
//
// The removal half matters more than it looks. A spec bump that DROPS a lab would
// otherwise leave that lab's stale lab.toml in the staging dir forever, where
// `sboot test` would happily still find and grade it — a learner passing checks
// the course has retired. Same reasoning for the copy fallback in linkOSTree: a file
// the learner deleted must disappear from the tree we build.
//
// Regular files and directories only. The spec bundles contain nothing else, so a
// symlink appearing in one would be a bug rather than a case to handle.
func syncTree(src, dst string) error { return syncOwn(src, dst, "", nil, nil) }

// syncOwn is syncTree of the paths in `own` alone, where `src` is `rel`: dst looks as if src
// held nothing else. nil is a whole folder, her source, but for what is built in it (herBuild);
// `copied` is copyOSTree's.
func syncOwn(src, dst, rel string, own pathSet, copied map[string][sha256.Size]byte) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return syncFile(src, dst, st.Mode().Perm())
	}
	if err := ownDir(dst); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	want := make(map[string]bool, len(entries))
	for _, e := range entries {
		s, d, r := filepath.Join(src, e.Name()), stagedPath(dst, e.Name()), path.Join(rel, e.Name())
		if !own.has(r) || own == nil && herBuild(rel, e.Name(), entries) {
			continue
		}
		switch {
		case e.IsDir():
			want[e.Name()] = true
			if err := syncOwn(s, d, r, own, copied); err != nil {
				return err
			}
		case e.Type().IsRegular():
			want[e.Name()] = true
			info, err := e.Info()
			if err != nil {
				return err
			}
			b, err := os.ReadFile(s)
			if err != nil {
				return err
			}
			if err := putFile(d, b, info.Mode().Perm()); err != nil {
				return err
			}
			if copied != nil && isSource(e.Name()) && !slices.ContainsFunc(strings.Split(r, "/"), isBuildOutput) {
				copied[r] = sha256.Sum256(b) // not read back: a virus scanner can hold a new file for a moment
			}
		}
	}
	staged, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, e := range staged {
		if want[e.Name()] || generatedDirs[e.Name()] {
			continue
		}
		if err := discard(filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// discard removes what stands in our folder and is not ours, or not any more. (os.RemoveAll follows
// no link either: it is dropped first so that it is said.)
func discard(p string) error {
	if err := dropLink(p); err != nil {
		return err
	}
	return os.RemoveAll(p)
}

// syncFile is putFile of a copy; the caller has made the folder.
func syncFile(src, dst string, mode os.FileMode) error {
	want, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return putFile(dst, want, mode)
}

// ── extraction (shared by the scaffold and every spec bundle) ────────────────────

// extractTarGz unpacks a bundle defensively: regular files and dirs only, clean
// relative paths. Every artifact we serve is built by allowlist, so anything else
// arriving here means something is wrong and stopping is the right answer.
func extractTarGz(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if name == "." {
			continue
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("illegal path in bundle: %q", hdr.Name)
		}
		target := filepath.Join(dest, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target) // a name twice in one bundle: the last counts, as a new file
			f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			// symlinks/devices are never legitimate in one of our bundles
			return fmt.Errorf("unsupported entry type in bundle: %q", hdr.Name)
		}
	}
}
