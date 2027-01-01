package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// tempFolderError is a folder for temporary files that the test machine cannot start in: the run
// stops before the build, as with no QEMU (G1451), and nothing is graded. Before it, a lab whose
// rows read the boot scored right code 0 there: "your kernel never ran" (G7174, G7992).
type tempFolderError struct {
	folder   string
	noSocket bool // the folder takes files and refuses a socket
	missing  bool // no folder is there, and makeTempFolder could not make one
	// neither: the folder takes no file, or is full
}

// Error is what the learner reads, whole. Permanent with sboot-v0.25.0, word for word
// (the CLI release policy); the PM's words.
func (e *tempFolderError) Error() string {
	unset := os.Getenv("TMPDIR") == "" // the system's own folder: `unset TMPDIR` would change nothing
	if e.missing {
		s := "Nothing was built or graded: the folder for temporary files, `" + e.folder + "`, does not exist, and sboot could not make it. " +
			"This is not about your code. "
		if unset {
			return s + "Choose a folder that exists with `export TMPDIR=\"/full/path\"`. Then run the same command again."
		}
		return s + "Its path may be misspelled, or its disk may not be connected. " +
			"Type `unset TMPDIR`, or choose a folder that exists with `export TMPDIR=\"/full/path\"`. Then run the same command again. " +
			"If this comes back in a new terminal, change the line that sets TMPDIR in your shell's start-up file."
	}
	if e.noSocket && unset {
		return "Nothing was built or graded: the folder for temporary files, `" + e.folder + "`, cannot hold a socket, a special kind of file that sboot needs to start your kernel. " +
			"This is a limit of sboot, not a mistake of yours. " +
			"Its disk may not allow one. " +
			"Choose a folder with a short path on another disk with `export TMPDIR=\"/full/path\"`. Then run the same command again. " +
			"To keep that folder in a new terminal, add the `export` line to your shell's start-up file."
	}
	if e.noSocket {
		return "Nothing was built or graded: the folder for temporary files, `" + e.folder + "`, cannot hold a socket, a special kind of file that sboot needs to start your kernel. " +
			"This is a limit of sboot, not a mistake of yours. " +
			"Its disk may not allow one (a FAT32 USB stick does not), or its path is too long. " +
			"Type `unset TMPDIR`, or choose a folder with a short path on another disk with `export TMPDIR=\"/full/path\"`. Then run the same command again. " +
			"If this comes back in a new terminal, change the line that sets TMPDIR in your shell's start-up file."
	}
	orUnset := "" // a Mac sets TMPDIR for everyone, so "if you set it yourself"
	if !unset {
		orUnset = "If you set TMPDIR yourself, you can also type `unset TMPDIR` to use the system's own folder. "
	}
	return "Nothing was built or graded: sboot cannot write to the folder for temporary files, `" + e.folder + "`. " +
		"This is not about your code. " +
		"Its disk may be full, you may not have permission to write there, or that path may not lead to a folder. " +
		"Free some space, or choose another folder with `export TMPDIR=\"/full/path\"`. " + orUnset + "Then run the same command again."
}

// makeTempFolder makes the folder for temporary files when it is not there: a course's build and the
// engine need it before the engine would make it. It says nothing, also when it fails: many labs pass
// without the folder, and tempFolderStop speaks for those that do not. A folder that was there keeps its
// mode, and one made here stays. Never a relative one: main drops such a TMPDIR (G7309), not on Windows.
func makeTempFolder() {
	if tmp := os.TempDir(); filepath.IsAbs(tmp) {
		_ = os.MkdirAll(tmp, 0o700)
	}
}

// tempFolderStop does in the folder for temporary files what the engine and QEMU are about to do
// there (grader/qemu.go captureRunOpts: a folder, QEMU's logs, its control socket) and removes it all.
// A folder that is not there by now could not be made (makeTempFolder), so the engine cannot either.
// nil when the trial works, and wherever a run could still pass:
//   - a lab that boots nothing for a row (readsTheBoot), and native Windows;
//   - a relative folder, which main leaves in no sboot that comes here (G7309).
func tempFolderStop(runDir, labDir string) error {
	if hostOS == "windows" || !readsTheBoot(runDir, labDir) {
		return nil
	}
	tmp := os.TempDir()
	if !filepath.IsAbs(tmp) {
		return nil
	}
	// Stat, for a link to nothing; ENOTDIR is a file in the way, `/file/x`.
	if _, err := os.Stat(tmp); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return &tempFolderError{folder: tmp, missing: true}
	}
	dir, err := tempTrialDir(tmp)
	if errors.Is(err, os.ErrExist) {
		return nil // every name was taken: nothing learned
	}
	if err != nil {
		return &tempFolderError{folder: tmp}
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "serial.log"), make([]byte, 4096), 0o600); err != nil {
		return &tempFolderError{folder: tmp}
	}
	l, err := net.Listen("unix", filepath.Join(dir, "qmp.sock"))
	if err != nil {
		full := errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
		return &tempFolderError{folder: tmp, noSocket: !full}
	}
	l.Close()
	return nil
}

// tempTrialDir makes a new folder in tmp whose name has 8 characters. The engine's, `roc-cap-<pid>`,
// has 9 or more, and QEMU takes a socket path one byte longer than Go does, so a path that is
// too long here is too long there. It is never a folder that was there before: it is removed after.
func tempTrialDir(tmp string) (dir string, err error) {
	for i := 0; i < 100; i++ {
		dir = filepath.Join(tmp, fmt.Sprintf("s%07d", (os.Getpid()+i)%10_000_000))
		if err = os.Mkdir(dir, 0o700); !errors.Is(err, os.ErrExist) {
			break
		}
	}
	return dir, err
}
