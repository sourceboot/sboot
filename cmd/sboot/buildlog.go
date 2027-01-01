// The build's own output, bounded and kept — the evidence channel a failed BUILD
// never had (rust-for-beginners review round, 2026-09-02; ledger G140).
//
// ── WHY THIS EXISTS ────────────────────────────────────────────────────────────
// Until now the build streamed straight to the terminal and nowhere else, so a run
// that died before a single check ran left the CLI knowing only THAT it failed. On
// three fresh machines that was the first thing a learner met — `linker cc not
// found` (Linux), `link.exe not found` (Windows), `No developer tools were found`
// (macOS) — and `sboot hint` could only hand them back to "the compiler's own
// output", which in that case is the operating system's error and not theirs.
// Answering it needs one thing: the text. So the build is teed.
//
// ── WHAT IS KEPT, AND WHY IT IS BOUNDED AT BOTH ENDS ───────────────────────────
// The head, because the first error is the one to fix and cargo puts it near the
// top; the tail, because a large course compiles dozens of crates before it fails
// and the head would be forty `Compiling …` lines. Everything between is dropped
// with a marker. Bytes are capped as well as lines: this text lands in state.json,
// which must stay small enough to rewrite on every run.
//
// It is stored RAW (minus ANSI colour, which is ours — see stripANSI), the same
// rule retree.go states for every non-display channel: matchers are written
// against what actually ran, never against what the terminal was shown.
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// ~40 lines of head is what the review round asked for; the tail is half that.
	buildLogHeadLines = 40
	buildLogTailLines = 20
	// The byte caps bound one pathological line (a linker printing a 200 KB
	// command line) rather than the line count.
	buildLogHeadBytes = 6 << 10
	buildLogTailBytes = 3 << 10
	// What a dropped middle looks like in the stored text.
	buildLogElision = "\n… [output trimmed] …\n"
)

// headTailCapture is an io.Writer that keeps the first N lines and the last M
// lines of what passes through it and forgets the rest. It never blocks, never
// grows, and never affects what the terminal sees — it is always the second half
// of an io.MultiWriter, so a failure to record cannot fail a build.
//
// The mutex is belt-and-braces: this binary has no goroutines today, but exec
// wires the child's stdout and stderr to two writers and a future change that
// splits them would otherwise be a data race nobody could reproduce.
type headTailCapture struct {
	mu   sync.Mutex
	head []byte
	// How many lines the head actually took. The head fills by LINES or by
	// BYTES, whichever first, and the elision marker has to be computed against
	// what it took rather than against the line cap — a build whose first lines
	// are long fills the head at line 3 and then drops middle lines like any
	// other, and comparing against 40 would hide that drop.
	headLines int
	tail      []string
	lines     int
	buf       []byte // the current partial line

	// The FIRST compiler error block, kept whole (G279, 2026-09-13). The head and
	// the tail are positional, and the first error is not: a build whose warnings
	// fill forty lines — any real crate with unused imports, or a noisy sibling
	// crate compiled first — put its first error in the dropped middle, and the
	// only error the record kept was the LAST one, in the tail. `sboot hint`
	// quotes and matches the first error, so the capture keeps it by what it IS.
	firstErr      []byte
	firstErrLines int
	firstErrState int // 0 looking, 1 inside the block, 2 done

	// The build is not cargo's (grade.go), so clang's, ld.lld's and make's forms open a
	// block too (cbuild.go). included holds the `In file included from` lines just above.
	notCargo bool
	inC      bool
	included []byte
}

const (
	// One rustc diagnostic with its snippet and a help block is well under this.
	buildLogFirstErrLines = 40
	buildLogFirstErrBytes = 3 << 10
	// Between the kept block and the head, when the block is stored separately.
	buildLogFirstErrMark = "… [the first error, kept whole] …\n"
)

// keepFirstError follows the stream for the first compiler error block, using the
// parser's own rules (buildhint.go: compileErrHeaderRe, isCargoSummary,
// startsTopLevel) on the colour-stripped line, so the capture and the reader can
// never disagree about which error is first.
func (c *headTailCapture) keepFirstError(l string) {
	plain := strings.TrimRight(stripANSI(l), " \t\r\n")
	switch c.firstErrState {
	case 0:
		m := compileErrHeaderRe.FindStringSubmatch(plain)
		if m == nil || (m[1] == "" && isCargoSummary(strings.TrimSpace(m[2]))) {
			if !c.notCargo || !c.opensCBlock(plain, l) {
				return
			}
		}
		c.firstErrState = 1
		c.firstErr = append(c.firstErr, l...)
		c.firstErrLines = 1
	case 1:
		ends := strings.TrimSpace(plain) == "" || startsTopLevel(plain)
		if c.inC {
			ends = endsCBlock(plain)
		}
		if ends ||
			c.firstErrLines >= buildLogFirstErrLines || len(c.firstErr)+len(l) > buildLogFirstErrBytes {
			c.firstErrState = 2
			return
		}
		c.firstErr = append(c.firstErr, l...)
		c.firstErrLines++
	}
}

// opensCBlock is whether this line opens a C build's error. The lines that say which file
// included a header come before the error in it, so they are held until it does.
func (c *headTailCapture) opensCBlock(plain, l string) bool {
	if cIncludedRe.MatchString(plain) {
		if len(c.included)+len(l) <= buildLogFirstErrBytes/2 {
			c.included = append(c.included, l...)
		}
		return false
	}
	_, _, _, c.inC = cHeader(plain)
	if c.inC {
		c.firstErr = append(c.firstErr, c.included...)
	}
	c.included = nil
	return c.inC
}

func newHeadTailCapture() *headTailCapture { return &headTailCapture{} }

func (c *headTailCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	for {
		i := bytes.IndexByte(c.buf, '\n')
		if i < 0 {
			break
		}
		c.addLine(string(c.buf[:i+1]))
		c.buf = c.buf[i+1:]
	}
	// A producer writing kilobytes with no newline (a progress bar redrawing
	// itself) must not grow the partial buffer without bound.
	if len(c.buf) > buildLogHeadBytes {
		c.addLine(string(c.buf))
		c.buf = c.buf[:0]
	}
	return len(p), nil
}

func (c *headTailCapture) addLine(l string) {
	c.keepFirstError(l)
	c.lines++
	if c.lines <= buildLogHeadLines && len(c.head) < buildLogHeadBytes {
		c.head = append(c.head, l...)
		c.headLines++
		return
	}
	c.tail = append(c.tail, l)
	if len(c.tail) > buildLogTailLines {
		c.tail = c.tail[1:]
	}
}

// text is the recorded output: head, an elision marker when anything was dropped,
// then the tail. ANSI colour is stripped — we may have asked the build for colour
// (grade.go) precisely because the terminal is a terminal, and an escape sequence
// in the middle of `error: linker \`cc\` not found` is how a signature match
// silently stops firing.
func (c *headTailCapture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.buf) > 0 {
		c.addLine(string(c.buf))
		c.buf = nil
	}
	out := string(c.head)
	// The first error goes FIRST when the head does not already hold it whole, so
	// the reader — which takes the first error it meets — meets it before any
	// partial copy the head may carry, and a state-file cap that cuts from the end
	// costs the tail rather than the one block `sboot hint` needs. A build whose
	// first error fits in the head is stored byte-identically to before.
	if block := string(c.firstErr); block != "" && !strings.Contains(out, block) {
		if !strings.HasSuffix(block, "\n") {
			block += "\n"
		}
		out = block + "\n" + buildLogFirstErrMark + out
	}
	if len(c.tail) > 0 {
		if c.lines > c.headLines+len(c.tail) {
			out += buildLogElision
		}
		tail := strings.Join(c.tail, "")
		if len(tail) > buildLogTailBytes {
			tail = tail[len(tail)-buildLogTailBytes:]
		}
		out += tail
	}
	return out
}

// downloadFailedMarker is the line a course's build tool prints on its ERROR stream,
// alone on its line, when the build stopped because a file could not be downloaded
// (sprint 23 #348). The learner's code is not what failed, so the CLI ends that build
// with downloadFailedLine instead of "fix the errors above". Permanent once a CLI that
// reads it is tagged: a released binary matches these bytes. The learner sees the line
// too, so it is words and not a token.
const downloadFailedMarker = "[sboot] download failed"

// markerWatch is an io.Writer that remembers whether one whole line of what passed
// through it was downloadFailedMarker. It watches the build's stderr alone, and the
// live stream rather than headTailCapture's record, which merges the two streams and
// drops the middle of a long build.
type markerWatch struct {
	line []byte // the current partial line, up to markerLineMax
	long bool   // the current line passed markerLineMax: it is not the marker
	seen bool
}

// Room for the marker, a colour sequence each side and a CR.
const markerLineMax = 256

func (w *markerWatch) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.add(p)
			return n, nil
		}
		w.add(p[:i])
		w.endLine()
		p = p[i+1:]
	}
}

func (w *markerWatch) add(b []byte) {
	if w.long || len(w.line)+len(b) > markerLineMax {
		w.long = true
		return
	}
	w.line = append(w.line, b...)
}

func (w *markerWatch) endLine() {
	line := stripANSI(string(w.line))
	// Or, under SBOOT_OFFLINE, cargo's own words for a crate it was not let download: every
	// version names its flag there.
	if !w.long && strings.TrimRight(line, " \t\r") == downloadFailedMarker || offline() && strings.Contains(line, "--offline") {
		w.seen = true
	}
	w.line, w.long = w.line[:0], false
}

// found is asked once the build has ended, so a last line with no newline counts.
func (w *markerWatch) found() bool {
	w.endLine()
	return w.seen
}

// downloadFailedLine is what a build that carried the marker ends with, for every verb
// that builds. "Not the cause", never "nothing is wrong with your code": the run
// stopped before anything checked it (the PM's words, 2026-12-22). The verb then names
// the next command: downloadRetryLine, or submit's own refusal (reportGateFailure).
const downloadFailedLine = "A download failed; your code is not the cause. The lines above say why."

// offlineBuildLine is downloadFailedLine under SBOOT_OFFLINE, where a build is told to download
// nothing (buildEnv), and offlineToolchainLine is for a pinned toolchain that is not here.
const (
	offlineBuildLine     = "SBOOT_OFFLINE is set, so nothing was downloaded, and this build needs something that is not on this machine. Your code was not judged."
	offlineToolchainLine = "sboot: SBOOT_OFFLINE is set, and the Rust toolchain this course uses is not on this machine, so nothing was built. Unset it and run this command again."
)

// downloadStopped is the line a build that stopped at a download ends with.
func downloadStopped() string {
	if offline() {
		return offlineBuildLine
	}
	return downloadFailedLine
}

// buildEnv is the environment of what the course has sboot start: its build, and what `sboot run`
// and `sboot debug` boot. It makes SBOOT_OFFLINE hold there (G5190): cargo by its own setting
// (the engine sets the same for the runs it grades), and any other tool, a course's curl among
// them, by a proxy that is not there. A server on this machine is still reached, and a NO_PROXY of
// hers opens nothing else. What remains: a program that asks the network itself, past both.
// rustup obeys neither, so toolchainHere asks before it.
// Her CDPATH is not in it: main drops that from sboot's own environment, which the engine has too (G7276).
func buildEnv() []string {
	env := os.Environ()
	if !offline() {
		return env
	}
	env = append(env, "CARGO_NET_OFFLINE=true", "no_proxy=localhost,127.0.0.1,::1", "NO_PROXY=localhost,127.0.0.1,::1")
	for _, name := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		env = append(env, name+"=http://127.0.0.1:9")
	}
	return env
}

// toolchainHere reports, under SBOOT_OFFLINE, whether the toolchain a staging root pins is on
// this machine, and says so when it is not. rustup's cargo installs a missing one, or a missing
// part of one, at any call; this call lets it look for them in a folder that does not exist.
func toolchainHere(run string) bool {
	if !offline() || !fileExists(filepath.Join(run, "rust-toolchain.toml")) {
		return true
	}
	cmd := exec.Command("cargo", "--version")
	cmd.Dir = run
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "RUSTUP_AUTO_INSTALL=") { // the engine does not pass it on
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "RUSTUP_DIST_SERVER=file:///sboot-offline", "RUSTUP_UPDATE_ROOT=file:///sboot-offline")
	out, err := cmd.CombinedOutput()
	// Only on rustup's own words for a download it set out to make. Whatever else is wrong with
	// this cargo, the build says it better.
	if err == nil || !bytes.Contains(out, []byte("syncing channel updates")) && !bytes.Contains(out, []byte("sboot-offline")) {
		return true
	}
	debugf("cargo --version in %s: %v\n%s", run, err, out)
	fmt.Fprintln(os.Stderr, offlineToolchainLine)
	return false
}

// downloadRetryLine names the command to run again; verb is the learner's.
func downloadRetryLine(verb, stage string) string {
	if offline() {
		return "Unset SBOOT_OFFLINE, then run `sboot " + verb + " " + stage + "` again. After that, the same command works with it set."
	}
	return "Check your connection, then run `sboot " + verb + " " + stage + "` again."
}

// stripANSI removes CSI/OSC escape sequences. Deliberately conservative: it drops
// only what it recognises as a sequence and leaves every other byte alone, so a
// build that prints no colour comes through byte-identical.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != 0x1b || i+1 >= len(s) {
			b.WriteByte(s[i])
			i++
			continue
		}
		switch s[i+1] {
		case '[': // CSI … final byte in @-~
			j := i + 2
			for j < len(s) && (s[j] < '@' || s[j] > '~') {
				j++
			}
			i = j + 1
		case ']': // OSC … BEL or ST
			j := i + 2
			for j < len(s) && s[j] != 0x07 {
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j++
					break
				}
				j++
			}
			i = j + 1
		default:
			i += 2 // a two-byte escape (ESC c, ESC =) — dropped whole
		}
	}
	return b.String()
}
