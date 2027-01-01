// Help — short by default, complete on request (ux-plan §5 + §12.2 rules 1/9).
//
// Bare `sboot` is NOT help any more: it is the orientation screen (status.go),
// exit 0. Help is a command (`sboot help`) and the GNU-floor flags (`--help`,
// `-h`), and the short form deliberately lists ONLY the learner verbs — the
// seven things a learner does — with everything else behind `sboot help --all`.
// `sboot where` is the canonical demotion: still real, still documented, out of
// the short list (ux-plan §5, "demoted to plumbing").
//
// VOCABULARY: "rung" is ours, not the learner's (the 2026-08-31 landing sweep;
// dogfood-2026-08-30.md follow-ups). It stays in this package's comments, type
// names and state keys — hint.go is built on the idea and the word is the right
// one there — but nothing a learner reads may use it. The hint line below said
// "one rung deeper per run", the last place it escaped; `G139` now scans every
// surface that answers a learner in this file's and hint.go's own words.
package main

import (
	"fmt"
	"io"
	"os"
)

const shortHelpText = `sboot — learn by building

usage: sboot [command] [args]      bare ` + "`sboot`" + ` shows where you are and what's next

  start [course]        create a course workspace and its git repo (no-arg lists the catalog)
  test [stage]          practice: grade a lab on this machine, as often as you like
  hint [stage] [check]  a hint for a failing check — one hint deeper per run
  explain [stage] [check]  the AI tutor on that check, fed your last run (--here: in this terminal)
  submit [stage]        official: check locally first, then upload for the server grade
  courses               the catalog + your progress
  login                 connect this machine to your account
  repo                  put this workspace on GitHub — a private repo, pushed (via gh)
  resume <path|url>     pick a course back up on this machine (clones a git URL first)

` + "`sboot help --all`" + ` lists every command, flag and environment variable.
`

func fullHelpText() string {
	return fmt.Sprintf(`sboot — learn by building

usage: sboot [command] [args]      bare `+"`sboot`"+` shows where you are and what's next

the learner verbs:
  start [course]        create a course workspace and its git repo (no-arg lists the catalog)
  test [stage]          practice: grade a lab on this machine, as often as you like
  hint [stage] [check]  a hint for a failing check — one hint deeper per run
  explain [stage] [check]  the AI tutor on that check, fed your last run (--here: in this terminal)
  submit [stage]        official: check locally first, then upload for the server grade
  courses               the catalog + your progress
  login                 connect this machine to your account (device connect)
  repo                  put this workspace on GitHub — a private repo, pushed (via gh)
  resume <path|url>     pick a course back up on this machine (clones a git URL first)

everything else:
  reveal [stage]        a lab's skeleton (marks it solution-assisted); the full reference after a pass
  logout                sign this machine out and remove the course files sboot downloaded
  whoami                who the current credential resolves to
  run [stage]           boot your kernel yourself: its shell here, or a picture of its screen
  debug [stage]         boot this stage under QEMU frozen for a debugger on :1234
  where                 print where your repo, tests and grader live
  upgrade [--force]     upgrade sboot itself to the latest release (runs the installer)
  completion SHELL      print tab completion for zsh, bash, fish or powershell
  version               print the version (also --version)
  help [--all]          this text (also --help, -h)

flags:
  --force, -f           submit a run whose checks failed (submit); go back to an
                        older latest release (upgrade)
  --here                answer in this terminal instead of opening the chat (explain)
  --message, -m TEXT    your question, instead of the one explain composes (explain)
  --json                machine-readable output on `+"`sboot`"+`, test and submit
  --checks              test: every check, one line each, instead of the task list
  --yes, -y             answer yes to every prompt (start, repo, reveal)
  --dir NAME            unpack into this folder instead of the course's own (start)
  --name NAME           create a repo of this name instead of the default (repo)
  --no-color            no ANSI color (NO_COLOR is honored too)
  --                    end of options; everything after is positional

the lab a bare test or hint picks:
  the lab your last run on this machine did not pass (a failed build, or a score
  below full marks), unless your account has verified it since; otherwise the
  first live lab your account has not verified. Name a stage to pick another.

environment:
  SBOOT_API_URL      platform URL           (default %s)
  SBOOT_TOKEN        your API token         (overrides `+"`sboot login`"+`'s stored one)
  SBOOT_COURSE       course id              (default: read from sboot.toml)
  SBOOT_COURSE_DIR   your course repo       (default: walk up from cwd)
  SBOOT_CACHE_DIR    tests + grader cache   (default: the OS data dir)
  SBOOT_STATE_DIR    login + local state    (default: the OS config dir)
  SBOOT_OFFLINE      set to keep sboot off the network: it sends and downloads
                     nothing, and opens no browser (cached tests still grade)
`, defaultAPI)
}

// printHelp writes the requested help to w. Help is the DATA of a help command,
// so the callers who answered a help request use stdout; usage errors reuse the
// short form on stderr.
func printHelp(w io.Writer, all bool) {
	if all {
		fmt.Fprint(w, fullHelpText())
		return
	}
	fmt.Fprint(w, shortHelpText)
}

// usageError reports a broken invocation: the error, then the imperative fix
// (§12.2 rule 2 — the LAST line is the next move). Exit 2, the usage code every
// suite already asserts on.
func usageError(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sboot: "+format+"\n", args...)
	fmt.Fprintln(os.Stderr, "sboot: `sboot help` lists the commands; `sboot help --all` lists everything.")
	exitWith(2)
}
