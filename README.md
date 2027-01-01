# sboot

The command-line tool for [SourceBoot](https://sourceboot.com) — a learn-by-building
platform where you write real systems (an operating system, a reader for SQLite files)
rather than watching someone else write them.

`sboot` is how you work: it sets up a lab, runs the tests **on your machine**, and
submits a run for an official grade.

## Install

```sh
curl -fsSL https://sourceboot.com/install.sh | sh
```

Or with Go:

```sh
go install github.com/sourceboot/sboot/cmd/sboot@latest
```

Binaries for Linux and macOS (amd64 and arm64) and Windows (amd64) are on the
[releases page](https://github.com/sourceboot/sboot/releases), with `SHA256SUMS`.

## Use

```sh
sboot start os-rust        # create your workspace and fetch the first lab's tests
sboot test 01-boot         # build it, boot it in QEMU, grade it on your machine
sboot submit 01-boot       # the official run; then press Complete on its page
sboot where                # where your repo, tests and grader live
sboot debug 04-debugging   # boot frozen, waiting for a debugger on :1234
sboot version
```

`sboot test` needs the lab's own toolchain (for the OS course: rustup, nasm, qemu).
`sboot help --all` lists the commands, flags and environment variables.

## How it works

**Practice is graded on your machine.** `sboot test` builds your code, runs it, and
checks what it actually did. `sboot test` never sends your source; `sboot submit` does.
When you are online, `sboot test` asks the platform which tests to use; when you are
also signed in, it records the run on your account: the score, and which checks passed.
Once a lab's tests are on your machine it also works with no network, and that run is
not recorded. `SBOOT_OFFLINE=1` keeps it that way.

**The grader itself is a separate program.** `sboot` downloads `sboot-judge` for your
platform alongside a course's tests, checks it against a published SHA-256 before
making it executable, and runs it locally. It is not in this repository and is not
MIT — `sboot where` prints where it landed, and it carries its own licence. Everything
that decides *what leaves your machine* is here, in this repo, and readable.

**`sboot submit` is the same checks, recorded.** It grades locally first and refuses to
submit a failing run, then uploads that run for the server to judge independently. The
difference between the two commands is not what is checked — it is who computes the
verdict that goes on your record.

**Two directories, on purpose.** Your code lives in a git repo you own and can publish;
our tests and grader live in a separate cache directory (`sboot where` prints both). A
portfolio repo that is mostly someone else's harness reads as "I did a tutorial"; your
kernel plus your commits reads as "I wrote a kernel."

## About this repository

This is the CLI only, mirrored from a private monorepo that also holds the course
content and grading rubrics. Pull requests are welcome here; changes are merged
upstream first and mirrored back, so a PR may land as an equivalent commit rather than
a merge. To report a problem, sign in with GitHub on
[the feedback page](https://sourceboot.com/feedback).

MIT licensed — see [LICENSE](LICENSE). What is NOT here: the grading engine
(`sboot-judge`, fetched per platform and separately licensed) and the course content —
the labs, the prose and the rubrics that say what each check looks for.
