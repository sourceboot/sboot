// A C course's build failure, read as buildhint.go reads rustc's (2026-12-26, sprint 23;
// the failure-guidance spec "Built 2026-12-26"; ledger G7220 to G7233).
//
// rustc opens a diagnostic with `error[E0308]: …` at the start of a line; a build of clang,
// ld.lld and make has three other forms, and make closes it with a line about none of them:
//
//	kernel/gfx.c:16:27: error: expected ';' after expression     clang
//	ld.lld: error: undefined symbol: gfx_rect                    the linker
//	make: *** No rule to make target `limine.conf', needed by …  make itself
//	make: *** [target/obj/kernel/gfx.c.o] Error 1                make's closing line, never the error
//
// A build started by cargo is never read here: the capture and `sboot hint` both ask
// the course's build command.
package main

import (
	"path/filepath"
	"regexp"
	"strings"
)

var (
	// clang's own form: a file, a line, a column.
	cErrRe  = regexp.MustCompile(`^([^\s|>][^|]*?:\d+(?::\d+)?): (?:fatal )?error: (.+)$`)
	cWarnRe = regexp.MustCompile(`^[^\s|>][^|]*?:\d+(?::\d+)?: warning: `)
	cNoteRe = regexp.MustCompile(`^([^\s|>][^|]*?:\d+(?::\d+)?): note: .+$`)
	// The files that led to a header, printed BEFORE the error in it, the learner's own first.
	cIncludedRe = regexp.MustCompile(`^In file included from (.+:\d+):$`)
	cSummaryRe  = regexp.MustCompile(`^\d+ (?:warnings?|errors?)(?: and \d+ errors?)? generated\.$`)
	// A tool speaking for itself: the linker, or clang's driver about its own arguments.
	cToolErrRe = regexp.MustCompile(`^(?:\S*/)?(ld\.lld|clang)(?:-\d+)?: (?:fatal )?error: (.+)$`)
	makeErrRe  = regexp.MustCompile(`^(?:\S*make(?:\[\d+\])?|([^\s:]+:\d+)): \*\*\* (.+)$`)
	// ld.lld's lines under an error. The others that open with `>>>` quote the linker script.
	lldWhereRe = regexp.MustCompile(`^>>> (?:referenced by|defined at|defined in|did you mean) ?.*$`)
	// `gfx.c:18 (/home/her/os/kernel/gfx.c:18)`: the file's name, then its path in brackets, which
	// may itself hold spaces and brackets.
	lldPlaceRe  = regexp.MustCompile(`^>>> (?:referenced by|defined at) (.+?:\d+) \((.+:\d+)\)$`)
	lldScriptRe = regexp.MustCompile(`^(\S+:\d+): (.+)$`)
)

// cHeader reads one line as the opening of a C build's error: the tool that speaks, where
// it says the error is ("" when it does not), and the message. A closing line is no opening.
func cHeader(line string) (from, loc, msg string, ok bool) {
	if m := cToolErrRe.FindStringSubmatch(line); m != nil {
		if strings.HasPrefix(m[2], "linker command failed") || strings.HasPrefix(m[2], "too many errors emitted") {
			return "", "", "", false
		}
		if m[1] == "clang" {
			return "compiler", "", m[2], true
		}
		if s := lldScriptRe.FindStringSubmatch(m[2]); s != nil {
			return "linker", s[1], s[2], true
		}
		return "linker", "", m[2], true
	}
	if m := makeErrRe.FindStringSubmatch(line); m != nil {
		// `[target] Error 1` closes a failure that something else has already reported, and make
		// says the other two after one.
		if strings.HasPrefix(m[2], "[") || strings.HasPrefix(m[2], "Waiting for unfinished jobs") || strings.HasPrefix(m[2], "Deleting ") {
			return "", "", "", false
		}
		return "make", m[1], m[2], true
	}
	if m := cErrRe.FindStringSubmatch(line); m != nil {
		return "compiler", m[1], m[2], true
	}
	return "", "", "", false
}

// endsCBlock is a line that belongs to the next diagnostic, or to none.
func endsCBlock(line string) bool {
	_, _, _, opens := cHeader(line)
	return opens || cWarnRe.MatchString(line) || cSummaryRe.MatchString(line) ||
		makeErrRe.MatchString(line) || cToolErrRe.MatchString(line)
}

// firstBuildError is firstCompileError for whichever language the build speaks. When a line
// in rustc's form comes first it is that reader's, in any project.
func firstBuildError(buildOut string, cargo bool) (compileError, bool) {
	if !cargo {
		if ce, ok := firstCError(buildOut); ok {
			return ce, true
		}
	}
	return firstCompileError(buildOut)
}

func firstCError(buildOut string) (compileError, bool) {
	lines := strings.Split(strings.ReplaceAll(buildOut, "\r\n", "\n"), "\n")
	var included []string // the run of `In file included from` lines just above
	for i, raw := range lines {
		line := strings.TrimRight(raw, " \t\r")
		if m := compileErrHeaderRe.FindStringSubmatch(line); m != nil && (m[1] != "" || !isCargoSummary(strings.TrimSpace(m[2]))) {
			return compileError{}, false
		}
		from, loc, msg, ok := cHeader(line)
		if !ok {
			if cIncludedRe.MatchString(line) {
				included = append(included, line)
			} else {
				included = nil
			}
			continue
		}
		ce := compileError{Header: line, Message: msg, From: from}
		// Kept: the header, clang's notes and ld.lld's own lines. Everything else under a
		// header is the learner's source, or the linker script, quoted back.
		match := append(append([]string{}, included...), line)
		var places []string
		if loc != "" {
			places = append(places, loc)
		}
		for _, bl := range lines[i+1:] {
			bl = strings.TrimRight(bl, " \t\r")
			if endsCBlock(bl) || strings.HasPrefix(bl, "… [") { // or the stored log's own marks
				break
			}
			if n := cNoteRe.FindStringSubmatch(bl); n != nil {
				match = append(match, bl)
				// Inside an assembler macro the error is at `<instantiation>:1:2`; the note
				// says where in her file.
				if len(places) == 1 && strings.HasPrefix(places[0], "<") {
					places[0] = n[1]
				}
				continue
			}
			if lldWhereRe.MatchString(bl) {
				match = append(match, bl)
				// Every place of a symbol defined twice, the first use of one never defined.
				if p := lldPlaceRe.FindStringSubmatch(bl); p != nil && strings.HasSuffix(p[2], p[1]) &&
					(len(places) == 0 || strings.HasPrefix(bl, ">>> defined at")) {
					places = append(places, p[2])
				}
			}
		}
		if len(places) > 0 {
			ce.Location, ce.Also = places[0], places[1:]
			ce.File = lineColRe.ReplaceAllString(ce.Location, "")
		}
		for _, l := range included {
			ce.Included = append(ce.Included, cIncludedRe.FindStringSubmatch(l)[1])
		}
		ce.Match = strings.Join(match, "\n")
		return ce, true
	}
	return compileError{}, false
}

// cSourceFile is a file a C course's learner writes, or a header it includes.
func cSourceFile(file string) bool {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".c", ".h", ".s", ".ld":
		return true
	}
	return false
}

// cargoCourse is whether this course builds with cargo, by the build line of its course.yaml.
// grade.go takes the LAB's own build line first, so a course whose labs name `make` and whose
// course.yaml names no build is read here as a cargo course: it gets the general answer.
func cargoCourse(course string) bool {
	return isCargo(argv(courseGrader(course).Build, defaultBuildCmd)[0])
}

// inProject spells a location as the learner's project does. `make -C os` starts the compiler
// inside that folder, so clang prints `kernel/gfx.c` for os/kernel/gfx.c, and ld.lld the whole
// path; where the test programs' build links her files into a folder of its own, ld.lld's path is
// the link's, so the link is followed. A file of the run that is not hers is named from the run's
// folder, and any other path is left as printed.
func inProject(loc, run string, r repo) string {
	file := lineColRe.ReplaceAllString(loc, "")
	at := loc[len(file):]
	if !filepath.IsAbs(file) {
		if file = filepath.Join(r.osDir(), file); !fileExists(file) {
			return loc
		}
	}
	for _, x := range []struct{ dir, as string }{
		{filepath.Join(run, stagedTree), r.treeName()}, {r.osDir(), r.treeName()}, {run, ""},
	} {
		for _, f := range []string{file, resolvedPath(file)} {
			for _, d := range []string{x.dir, resolvedPath(x.dir)} {
				if rest, ok := strings.CutPrefix(f, d+string(filepath.Separator)); ok {
					return filepath.Join(x.as, rest) + at
				}
			}
		}
	}
	return loc
}

func resolvedPath(p string) string {
	if q, err := filepath.EvalSymlinks(p); err == nil {
		return q
	}
	return p
}

// ── a tool the build needs that is not on this machine ────────────────────────

var (
	// The C courses' own tools/toolchain.sh, which looks for both before anything is built.
	noCToolRe = regexp.MustCompile(`(?m)^[A-Za-z0-9-]+: no (clang|ld\.lld)\b.* was found\.\s*$`)
	// make's words, and a shell's, for a command that is not there.
	noCommandRe = regexp.MustCompile(`(?m)^(?:\S*make(?:\[\d+\])?|(?:\S*/)?(?:ba|da|z)?sh)(?:: (?:line )?\d+)?: (clang|ld\.lld)(?:-\d+)?: (?:No such file or directory|(?:[Cc]ommand )?not found)\s*$`)
)

// missingCTools names what a C course's build did not find on this machine: clang, ld.lld,
// or both. On a Mac without Apple's tools `make` itself is the installer's stand-in, and
// what it prints there means no clang. A clang that failed the course's check is there.
func missingCTools(goos, buildOut string) []string {
	found := map[string]bool{"clang": goos == "darwin" && missingLinker(goos, buildOut)}
	for _, re := range []*regexp.Regexp{noCToolRe, noCommandRe} {
		for _, m := range re.FindAllStringSubmatch(buildOut, -1) {
			if m[1] == "clang" && failedClang(buildOut) != "" {
				continue
			}
			found[m[1]] = true
		}
	}
	var tools []string
	for _, t := range []string{"clang", "ld.lld"} {
		if found[t] {
			tools = append(tools, t)
		}
	}
	return tools
}

// ── a clang that is there and failed the course's check ───────────────────────

// toolchain.sh tries each clang on a small program and, when none passes, prints the same "no
// clang … was found" as when there is none. So the run looks for itself (noteFailedClang) and
// writes what it found on the first line of the build's record, where `sboot hint` reads it later:
// she may install one between the two.
const clangHereMark = "… [clang is on this machine] "

var clangHereRe = regexp.MustCompile(`^` + regexp.QuoteMeta(clangHereMark) + `(.+)\n`)

// runErrorClangFailed is hint.go's reason for it; telemetry sends `toolchain`, as for a missing tool.
const runErrorClangFailed = "toolchain:clang-check"

// script is the course's toolchain.sh, the copy the build ran.
func noteFailedClang(goos, buildOut, script string) string {
	for _, m := range noCToolRe.FindAllStringSubmatch(buildOut, -1) {
		if m[1] == "clang" {
			if p := clangTried(goos, script); p != "" {
				return clangHereMark + p + "\n" + buildOut
			}
		}
	}
	return buildOut
}

// failedClang is the clang that failed the check in this record, or "".
func failedClang(buildOut string) string {
	if m := clangHereRe.FindStringSubmatch(buildOut); m != nil {
		return m[1]
	}
	return ""
}

// The versions toolchain.sh tries, in its own words. The courses' lists differ, so they are read:
// one it never tried did not fail, and that learner needs the install line.
var clangVersionsRe = regexp.MustCompile(`(?m)^versions="([0-9 ]+)"$`)

// clangTried is the first clang on this machine among those the script tries, or "". Without
// Apple's tools a Mac's /usr/bin/clang is the installer's stand-in and no clang.
func clangTried(goos, script string) string {
	if devToolsAbsent(goos) {
		return ""
	}
	names := []string{"clang", "/opt/homebrew/opt/llvm/bin/clang", "/usr/local/opt/llvm/bin/clang"}
	if m := clangVersionsRe.FindStringSubmatch(script); m != nil {
		for _, v := range strings.Fields(m[1]) {
			names = append(names, "clang-"+v, "/usr/lib/llvm-"+v+"/bin/clang",
				"/opt/homebrew/opt/llvm@"+v+"/bin/clang", "/usr/local/opt/llvm@"+v+"/bin/clang")
		}
	}
	for _, n := range names {
		if p, err := lookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// The words for it, all of them here (the product manager's, 2026-12-27): the run's last line, what
// `sboot hint` opens on, what the submit gate waits for, and what to look at. Never "check": on
// these screens that is a graded line of the lab.
const (
	clangFailedRun  = "BUILD FAILED — not your code: `%s` is on this machine, but the course tried it on a small program and that failed, so nothing was scored."
	clangFailedHint = "What `sboot` saw: `%s` is on your machine, but the course tried it on a small program and that failed. That is your machine, not your code."
	clangFailedGate = "   The build stopped at clang, before your code (what to look at is above);"
)

func clangFailedLines(clang string) []string {
	return []string{
		"Look at these three things:",
		"1. Does clang start? This should print a version:",
		"     " + quoteIfSpaced(clang) + " --version",
		"   If it prints an error, clang itself is broken: remove it and install it again, the way you installed it.",
		"2. Is the disk with the folder for temporary files full? This prints the space left on it:",
		"     df -h \"${TMPDIR:-/tmp}\"",
		"   If `Avail` is 0 or close to it, free some space there.",
		"3. Does the build's output say `Permission denied`? Then programs may not run from that folder. Use one in your home folder:",
		"     mkdir -p ~/tmp",
		"     export TMPDIR=~/tmp",
		"   This holds for this terminal only. To keep it, add the second line to your shell's start-up file.",
		"If it is none of these, please tell us, from \"Report a problem with this lab\" on the lab's page.",
	}
}

// isCTool is a tool cInstallHint answers for.
func isCTool(tool string) bool {
	return tool == "clang" || tool == "ld.lld" || tool == "make"
}

// cInstallHint is what to type for them on this system. No sizes: the course's lab 00 has them.
func cInstallHint(tools []string) []string {
	var apple, pkgs []string
	lld := false
	for _, t := range tools {
		if t == "ld.lld" {
			lld = true
			pkgs = append(pkgs, "lld")
			continue
		}
		apple, pkgs = append(apple, t), append(pkgs, t)
	}
	switch hostOS {
	case "darwin":
		var out []string
		if len(apple) > 0 {
			out = append(out, "Install "+strings.Join(apple, " and ")+" with Apple's Command Line Tools ("+cltInstallNote+"):", "  "+cltInstallLine)
			out = append(out, cltQueuedNote...)
		}
		if lld {
			out = append(out, "Install the linker, ld.lld, with Homebrew:", "  brew install lld")
		}
		return out
	case "windows":
		return qemuOnWSL2()
	}
	return []string{linuxInstallLine(strings.Join(pkgs, " "))}
}
