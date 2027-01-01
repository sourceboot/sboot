// The learner's REPO — the half of the old single workspace that is theirs.
//
// ── WHY THERE ARE TWO DIRECTORIES NOW (the workspace-split design, 2026-07-26) ─
//
// Until 2026-07-26 one directory held everything: the learner's `os/` tree AND our
// `labs/*/lab.toml` + `xtask/`. Under the learner-owned-repo model that directory
// becomes a git repo they push and show people, so publishing it republished our
// tests and grading engine too — possibly without realising.
//
// THE PRIMARY ARGUMENT IS PORTFOLIO QUALITY, NOT ANTI-LEAK. Nothing here is secret
// (D1 published every check) and `xtask` is destined to be open-sourced regardless.
// The reason to split is that a repo which is mostly our harness reads as "I did a
// tutorial", and a repo that is `os/` plus the learner's own commits reads as "I
// wrote a kernel." Minimising our footprint makes their portfolio genuinely better —
// which is the entire point of the learner-owned-repo model, so learner and business
// interests point the same way here. That is why this is worth doing at all.
//
// It is deliberately NOT done with `.gitignore`. That file is advisory: `git add -f`,
// zipping the folder, a different git client and any commit-everything editor all
// bypass it, and the concern is specifically *unknowing* publication. A separate path
// on disk is the only real guarantee. (We still write a `.gitignore`, for build
// artifacts — that is a different job.)
//
// So their repo is:
//
//	my-os-kernel/
//	├── os/{boot,kernel,shared}/   skeleton + their code
//	├── .cargo/config.toml         build settings
//	├── rust-toolchain.toml        pinned nightly, so plain `cargo build` works
//	├── sboot.toml                 which course this is — the ONLY marker we need
//	├── README.md                  ours; also a discovery surface
//	├── LICENSE                    MIT — this is theirs to publish
//	└── .gitignore
//
// and ours lives in the sboot data dir (see cache.go).
//
// ── WHY sboot.toml AND NOT ZERO FOOTPRINT ───────────────────────────────────────
// The tempting alternative was a mapping in ~/.config/sboot keyed by repo path, so
// their repo carried literally nothing of ours. It is more aligned with "the less of
// ours the better", and it was rejected because it breaks on move, rename, clone and
// second machine, and would need an `sboot link` to re-attach. One tiny explicit file
// beats fragile inference.
package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// manifestName is the marker file. Workspace detection used to look for `labs/` +
// `xtask/`; both of those moved out of the repo, so this is what identifies it now.
const manifestName = "sboot.toml"

// repo is a located learner repository.
type repo struct {
	dir    string // absolute path to the repo root
	course string // course id, from sboot.toml (or an env override)
	tree   string // the learner's source dir, from sboot.toml; "" means defaultTree
	// submit's: her source files as a staged copy got them (cache.go copyOSTree); empty through a link.
	copied map[string][sha256.Size]byte
}

// defaultTree is the learner's source directory when a course does not name one.
//
// It is "os" for the oldest of reasons — every course was an OS course — and it stays
// the default because changing it would rename the tree under everyone who already has
// a repo. A course names its own with `tree:` in course.yaml, which reaches the client
// on the spec manifest and is written into sboot.toml by `sboot start`.
//
// Added 2026-08-18 for `rust-for-systems`, which reads SQLite files: shipping a learner a
// top-level `os/` holding a database reader — and an error message naming `os/` in a
// course with no operating system in it — was the kind of detail that reads as
// carelessness. It is now-or-never by nature: once a learner has pushed the repo, the
// directory name is in their history and their muscle memory.
const defaultTree = "os"

// osDir is the tree the learner actually writes, and the only thing `sboot submit`
// uploads. Named osDir, not treeDir, because renaming it would touch every caller for
// no behavioural gain — the STAGED name is still `os` (cache.go), so nothing about the
// build commands or `grader.build` changes with this.
func (r repo) osDir() string { return filepath.Join(r.dir, r.treeName()) }

// treeName is the directory name alone, for messages that have to say it out loud.
func (r repo) treeName() string { return treeOr(r.tree) }

// treeOr resolves a possibly-empty tree name, for the callers that have the raw
// spec value rather than a repo (`sboot start`, which writes the repo before one
// exists).
func treeOr(tree string) string {
	if tree == "" {
		return defaultTree
	}
	return tree
}

// stagedTree is the name the learner's tree ALWAYS has inside the grader's staging
// root: cache.go's linkOSTree points `<run>/os` at `<repo>/<tree>` whatever the
// course calls it. Course build commands are written against that root, which is
// why a command shown to the LEARNER has to be translated back to their own
// directory name before it can be run from their repo (repoBuildCmd).
const stagedTree = "os"

// repoBuildCmd rewrites a course's build command from the staging root's spelling
// into the learner's own, so the README's "Build it" section names a path that
// exists in a fresh clone. `cargo build --tests --manifest-path os/Cargo.toml`
// becomes `--manifest-path db/Cargo.toml` for a course whose tree is `db`.
//
// A NO-OP for every course that keeps the default tree, by the first line — which
// is what makes it impossible for this to change what os-rust, kernel-in-c or kernel-in-rust
// print. The rewrite is per argv token (`-C os`, `--manifest-path os/…`,
// `--manifest-path=os/…`) rather than a substring replace, so a word that merely
// contains "os" is left alone.
func repoBuildCmd(build, tree string) string {
	tree = treeOr(tree)
	if tree == stagedTree {
		return build
	}
	fields := strings.Fields(build)
	for i, f := range fields {
		if flag, val, ok := strings.Cut(f, "="); ok {
			fields[i] = flag + "=" + retree(val, tree)
			continue
		}
		fields[i] = retree(f, tree)
	}
	return strings.Join(fields, " ")
}

func retree(token, tree string) string {
	switch {
	case token == stagedTree:
		return tree
	case strings.HasPrefix(token, stagedTree+"/"):
		return tree + strings.TrimPrefix(token, stagedTree)
	}
	return token
}

// courseBoots reports whether this course runs a machine, as opposed to running
// commands on the learner's own host.
//
// `capture: cmd` in course.yaml's `grader:` block is exactly that declaration —
// "the evidence is a command's output, nothing boots" — and it is what tells a
// Rust-course learner from an OS-course one. Everything else, including the empty
// default, boots: an unknown course is described as an OS course because that is
// what every course with no `capture` key is.
//
// It decides two learner-facing claims that used to be unconditional: whether the
// generated README tells them to install an emulator, and whether what their tree
// holds may be called a kernel (dogfood F00-2/3, 2026-08-19 — `rust-for-systems` was told
// to install `qemu-system-x86_64` for a course whose own lesson says "no assembler,
// no emulator, no C compiler").
func courseBoots(course string) bool { return courseGrader(course).Capture != "cmd" }

// treeSubject names what the learner's tree holds, in the register the course has
// earned. A course that never boots has no kernel in it and must not be told it has.
func treeSubject(course string) string {
	if courseBoots(course) {
		return "your kernel"
	}
	return "your own code"
}

// rustChannel reads the toolchain channel a repo pins, or "" when it pins none.
// Hand-rolled for the same reason courseRe is: this is one line of a file we ship.
var channelRe = regexp.MustCompile(`(?m)^\s*channel\s*=\s*"([^"]+)"`)

func rustChannel(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "rust-toolchain.toml"))
	if err != nil {
		return ""
	}
	if m := channelRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// findRepo locates the learner's repo by walking up from the cwd looking for
// sboot.toml, and resolves which course it is.
//
// Course precedence: SBOOT_COURSE (explicit override, used by tests and by anyone
// running two courses out of one tree) → sboot.toml → the default course.
func findRepo() (repo, error) {
	dir := os.Getenv("SBOOT_COURSE_DIR")
	if dir == "" {
		start, err := os.Getwd()
		if err != nil {
			return repo{}, err
		}
		found, err := walkUpForManifest(start)
		if err != nil {
			return repo{}, err
		}
		dir = found
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return repo{}, err
	}

	course := os.Getenv("SBOOT_COURSE")
	if course == "" {
		course = courseFromManifest(abs)
	}
	if course == "" {
		course = defaultCourse
	}
	return repo{dir: abs, course: course, tree: treeFromManifest(abs)}, nil
}

func walkUpForManifest(start string) (string, error) {
	dir := start
	for {
		if st, err := os.Stat(filepath.Join(dir, manifestName)); err == nil && !st.IsDir() {
			return dir, nil
		}
		// A pre-split workspace has no sboot.toml but is recognisable, and telling
		// someone "not a workspace" while they are standing in one they used
		// yesterday is the worst version of this error. There are no released
		// `sboot-v*` binaries yet so nobody can really be in this state, but the
		// message costs four lines and removes a whole class of confused report.
		if isPreSplitWorkspace(dir) {
			return "", fmt.Errorf("%s looks like a pre-split workspace (it has labs/ + xtask/ in it).\n"+
				"  Those now live outside your repo — see `sboot where`.\n"+
				"  To adopt this directory: delete labs/ and xtask/, then create %s containing\n"+
				"    course = %q",
				dir, manifestName, defaultCourse)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s found above the current directory.\n"+
				"  Run this inside your course repo, or create one with `sboot start`.\n"+
				"  (Override with SBOOT_COURSE_DIR.)", manifestName)
		}
		dir = parent
	}
}

func isPreSplitWorkspace(dir string) bool {
	for _, sub := range []string{"labs", "xtask"} {
		if st, err := os.Stat(filepath.Join(dir, sub)); err != nil || !st.IsDir() {
			return false
		}
	}
	return true
}

// courseRe reads `course = "os-rust"` out of sboot.toml. Hand-rolled rather than a
// TOML dependency: the file is two lines that we write ourselves, and the harness
// has no third-party dependencies at all — that is worth more than generality here.
var courseRe = regexp.MustCompile(`(?m)^\s*course\s*=\s*"([^"]+)"`)

// Same one-line shape as courseRe, and absent from every manifest written before
// 2026-08-18 — which is exactly why it falls back to defaultTree rather than erroring.
var treeRe = regexp.MustCompile(`(?m)^\s*tree\s*=\s*"([^"]+)"`)

func treeFromManifest(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return ""
	}
	if m := treeRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

func courseFromManifest(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return ""
	}
	if m := courseRe.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

// ── the files `sboot start` writes into their repo ──────────────────────────────
//
// These are generated here rather than shipped inside the scaffold tarball because
// each needs something only the client knows: which course this repo is, the course's
// catalog title, its first lab, and which site to link back to. Keeping them out of
// the tarball also means one scaffold serves every course.

// `title` and `firstStage` come from the course's spec manifest, so the README names
// the course the way the catalog does and points at a lab that actually exists. Without the
// manifest (`known` false, a repair only) there is no README: it would be a guess (G6662).
func writeRepoFiles(dir, course, title, firstStage, tree string, known bool) error {
	for _, f := range []struct {
		name string
		body string
	}{
		{manifestName, sbootToml(course, tree)},
		{"LICENSE", mitLicense()},
		{".gitignore", gitignore()},
		{"README.md", readme(course, title, firstStage, tree, buildHint(course, tree))},
	} {
		if f.name == "README.md" && !known {
			continue
		}
		p := filepath.Join(dir, f.name)
		// Never clobber: a learner re-running `sboot start` in a repo they have
		// edited (or one whose README they rewrote, which is exactly what a good
		// portfolio repo looks like) must not lose it.
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := os.WriteFile(p, []byte(f.body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func sbootToml(course, tree string) string {
	// The `tree` line is written ONLY when the course names a non-default one, so every
	// existing repo's manifest stays byte-identical and older binaries — which know
	// nothing of the key — keep reading these files unchanged.
	extra := ""
	if tree != "" && tree != defaultTree {
		extra = fmt.Sprintf("# Your source lives in %s/ for this course.\ntree = %q\n", tree, tree)
	}
	// ASCII ONLY in this file (D-WIN-9, 2026-09-13): stock Windows PowerShell 5.1
	// decodes a BOM-less UTF-8 file as the ANSI code page, so an em dash here
	// rendered as `â€"` in the first file a learner opens with `type`. The README
	// keeps its typography — GitHub renders it — but this one is read in a shell.
	return fmt.Sprintf(`# This file tells the `+"`sboot`"+` CLI which %s course this repo is for.
# Everything else -- the tests and the grading engine -- lives outside this repo:
# run `+"`sboot where`"+` to see exactly where.
course = %q
`, brandName, course) + extra
}

// MIT, per the workspace-split design "Licensing, per artifact" (2026-07-26).
//
// Three artifacts take three licences, and that split is what dissolves the apparent
// conflict between "all rights reserved" and "publish your portfolio repo": what the
// learner publishes is not what we reserve. The scaffold in this repo is MIT — chosen
// over Apache-2.0 because it puts no NOTICE-file obligation on a learner who forks or
// publishes. The tests and grading engine, which live in the sboot data dir and never
// in this repo, stay all rights reserved.
func mitLicense() string {
	return `MIT License

Copyright (c) 2026 Puneet Kaushik

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`
}

// The .gitignore covers BUILD ARTIFACTS only. It is emphatically not the mechanism
// that keeps our tests and grader out of this repo — those are not on this path at
// all, which is a guarantee rather than a request (see the file header).
func gitignore() string {
	return `# Build artifacts. Cargo target dirs are large and machine-specific.
target/
build/

# Editor / OS noise
.DS_Store
*.swp
`
}

// ignoreOwnFolders keeps sboot's own folders out of the project's git, when they are inside it
// (G5217): SBOOT_CACHE_DIR, SBOOT_STATE_DIR or XDG_DATA_HOME can put the course's tests, the
// engine and the sign-in there, and `git add -A` would take them. Each is one line added at the
// end of .gitignore under a line that says why; nothing she wrote there is changed.
func ignoreOwnFolders(dir string) {
	real := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return p
	}
	data, _ := cacheDir()
	state, _ := stateDir()
	file := filepath.Join(dir, ".gitignore")
	b, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		debugf("%s cannot be read: %v", file, err)
		return
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		have[strings.Trim(strings.TrimSpace(line), "/")] = true
	}
	add := ""
	for _, own := range []string{data, state} {
		rel, err := filepath.Rel(real(dir), real(own))
		if own == "" || err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if rel == "." { // her project is the folder: only what sboot makes in it
			if own != data {
				continue
			}
			rel = "courses"
		}
		rel = regexp.MustCompile(`[\\*?\[]`).ReplaceAllString(filepath.ToSlash(rel), `\$0`)
		if !have[rel] {
			have[rel] = true
			add += "/" + rel + "/\n"
		}
	}
	if add == "" {
		return
	}
	add = "# Added by sboot: its own files, such as the course's tests or your sign-in. Keep them out of git.\n" + add
	if len(b) > 0 && b[len(b)-1] != '\n' {
		add = "\n" + add
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		_, err = f.WriteString(add)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		debugf("%s was not added to: %v", file, err)
		return
	}
	fmt.Fprintln(os.Stderr, "sboot: note: sboot's own files are inside this project, so it added them to the end of .gitignore, to keep them out of your commits.\n"+
		"sboot: if you committed them before, git still has them: .gitignore does not take them out.")
}

// The README is ours, and it is also a DISCOVERY SURFACE: this repo is meant to be
// public, so anyone who lands on it should be able to find the course (plan.md's
// public-template-repo item). It leads with what the learner built, because that is
// what a reader — or a hiring manager — came for.
// buildHint is the README's "Build it" section, DERIVED FROM THE COURSE'S OWN
// BUILD COMMAND — the resolved `grader.build` on the cached spec manifest, the
// same value `sboot test` executes.
//
// It used to sniff the scaffold's files: any repo with a rust-toolchain.toml got
// "cd os/kernel && cargo build --release … you need a nightly Rust toolchain".
// For kernel-in-rust every word of that is false — stable Rust, built by `cargo xtask`
// as one workspace — and the README is the most visible file the learner has:
// the whole point of the learner-owned repo is that it reads like their work,
// not like a template nobody looked at. The build command cannot lie the way a
// file sniff can, because it is literally what grades the repo.
//
// The two known course shapes keep their existing text VERBATIM, keyed on the
// course id AND its exact resolved command (os-rust's default and kernel-in-c's
// `make -C os`). The command alone is not enough: kernel-in-rust's course-level
// fallback is ALSO `cargo xtask build`, and its repo is stable Rust with the
// workspace at `os/`, so the os-rust text ("nightly", `cd os/kernel && cargo
// build --release`) would be false in every particular. Anything not matching
// a known pair gets an honest section built around its actual command — printed
// only when that command runs in the learner's repo as written (runsInRepo), and
// otherwise pointing at `sboot test`, which always does (S3D-1). A blank command
// cannot happen (the default fills it).
//
// TWO THINGS THE GENERIC BRANCH GOT WRONG until 2026-08-23 (dogfood F00-3), both
// because it took the command from the manifest and nothing else from anywhere:
// the command is written against the GRADER'S STAGING ROOT, where the learner's
// tree is always `os`, so `--manifest-path os/Cargo.toml` was presented as working
// "on a fresh clone" of a repo whose tree is `db/` — and it was in fact
// `error: manifest path 'os/Cargo.toml' does not exist`. And the emulator was
// named unconditionally, in a course that says twice that it needs none.
func buildHint(course, tree string) string {
	build := strings.TrimSpace(courseGrader(course).Build)
	if build == "" {
		build = defaultBuildCmd
	}
	switch {
	case course == "os-rust" && build == defaultBuildCmd: // text unchanged
		return `## Build it

The toolchain is pinned by ` + "`rust-toolchain.toml`" + `, so a plain build works on a
fresh clone:

    cd os/kernel && cargo build --release

You need a nightly Rust toolchain (rustup installs the pinned one from that file),
plus ` + "`nasm`" + ` and ` + "`qemu-system-x86_64`" + `.
`
	case course == "kernel-in-c" && build == "make -C os": // text unchanged
		return `## Build it

A plain build works on a fresh clone, with no course tooling installed:

    make -C os

You need a C compiler (` + "`gcc`" + ` or ` + "`clang`" + `), ` + "`binutils`" + `, ` + "`nasm`" + ` and
` + "`qemu-system-x86_64`" + `. ` + "`make -C os run`" + ` boots it; ` + "`make -C os verify`" + ` boots it
and checks the markers.
`
	}
	toolchain := "You need the course's toolchain installed"
	if strings.HasPrefix(build, "cargo ") {
		toolchain = "You need Rust (rustup installs it; if the repo carries a " +
			"`rust-toolchain.toml`, that pins the exact toolchain)"
	}
	emulator := ""
	if courseBoots(course) {
		emulator = ", plus " + "`qemu-system-x86_64`" + " to run what it builds"
	}
	if !runsInRepo(build) {
		// The command is the COURSE'S, not the repo's (S3D-1, 2026-10-21): naming it
		// would hand the learner `error: no such command: xtask`. `sboot test` is the
		// learner's interface (Puneet, 2026-10-03), so it is the build line here.
		return `## Build it

` + "`sboot test`" + ` builds it for you, with the same build the official grade uses (see
*Grade it* below).

` + toolchain + emulator + `.
`
	}
	return `## Build it

The course builds with one command — the same one ` + "`sboot test`" + ` runs for you:

    ` + repoBuildCmd(build, tree) + `

` + toolchain + emulator + `.
`
}

// runsInRepo reports whether a course's build command, written against the
// grader's staging root, also runs in the learner's repo as written once
// repoBuildCmd has renamed the tree — which is the only case in which the README
// may print it (S3D-1, 2026-10-21).
//
// The staging root holds more than the learner's tree: the course-owned `xtask/`
// and the `.cargo/config.toml` whose alias makes `cargo xtask` a command. None of
// that is in the repo, so `cargo xtask image` (kernel-in-rust) and the default
// `cargo xtask build` (x86-64-essentials, which has no `grader:` block) answered
// `error: no such command: xtask` in every repo that printed them. A command runs
// in the repo only when BOTH hold:
//   - its program is one the repo can answer: `make`, or `cargo` with a subcommand
//     built into cargo (an alias or a `cargo-<x>` plugin is course tooling);
//   - it addresses the learner's tree by path (`--manifest-path os/…`, `-C os`),
//     because a command that names no path builds whatever the staging root's
//     own manifest is, and that manifest is not in the repo either.
//
// Deliberately an allowlist: an unrecognised command falls back to `sboot test`,
// which is always true, rather than to a line that might not run. The test
// holding this (TestTheReadmeBuildLineRunsInTheLearnersRepo, G1335) checks every
// committed course template against what the README names.
func runsInRepo(build string) bool {
	fields := strings.Fields(build)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "make":
	case "cargo":
		if len(fields) < 2 || !cargoBuiltin[fields[1]] {
			return false
		}
	default:
		return false
	}
	for _, f := range fields[1:] {
		if _, val, ok := strings.Cut(f, "="); ok {
			f = val
		}
		if f == stagedTree || strings.HasPrefix(f, stagedTree+"/") {
			return true
		}
	}
	return false
}

// cargoBuiltin is the cargo subcommands that need nothing but a manifest — the
// ones a course's build could plausibly be. Anything else is resolved through an
// alias or a plugin, which is course tooling and not in the repo.
var cargoBuiltin = map[string]bool{
	"build": true, "check": true, "test": true, "run": true,
	"clippy": true, "doc": true, "bench": true, "rustc": true,
}

func readme(course, title, firstStage, tree, build string) string {
	if title == "" {
		title = course
	}
	if firstStage == "" {
		firstStage = "01-boot"
	}
	tree = treeOr(tree)
	// What the tree holds, in the course's own terms. An OS course keeps the
	// sentence about its kernel; a course that boots nothing gets one that is
	// true of it, rather than a kernel it will never write (dogfood F00-2). The
	// README speaks in the learner's name, so it claims the kernel and not the boot
	// code, which is ours. These sentences are the founder's words (G5435): one text
	// for every course, frozen in each project a release starts, so nothing in them
	// may name a file or a place that only one course has.
	mine := "The kernel under `" + tree + "/` is my work, built lab by lab on " + brandName + "'s\nstarter code."
	if !courseBoots(course) {
		mine = "Everything under `" + tree + "/` is mine: every line of it written by me,\nlab by lab."
	}
	return fmt.Sprintf(`# %[1]s

My work on **%[1]s**, a %[2]s path — you build the real system instead of watching
someone build it.

%[8]s

%[6]s
## Grade it

The course's tests are deliberately **not** in this repo — they live in the %[2]s
data directory, and the grader is the `+"`sboot`"+` command itself, so publishing
this repo publishes none of them:

    sboot where           # prints where both live
    sboot test %[3]s    # practice run, as often as you like
    sboot submit %[3]s  # the official grade

## The course

%[4]s/courses/%[5]s

---

The `+"`%[7]s/`"+` scaffold this started from is MIT-licensed (see LICENSE), except
any file in it that is under another licence, which stays under that licence; the
course prose, tests and grader are %[2]s's and are not redistributable.
`, title, brandName, firstStage, siteURL(), course, build, tree, mine)
}
