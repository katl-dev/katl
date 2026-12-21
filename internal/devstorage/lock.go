package devstorage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// LockFDEnv names the environment variable through which a process inherits a
// lock that its parent holds, as the number of the descriptor.
const LockFDEnv = "KATL_MKOSI_LOCK_FD"

// ErrLocked is returned by TryAcquire when another process holds the lock.
var ErrLocked = errors.New("lock is held")

// Lock is an exclusive lock on a file. The kernel drops it when the last
// process that has the open file description exits, so a killed holder never
// leaves it held. The file's contents name the holder, for a waiter's message.
type Lock struct {
	file *os.File
}

// Acquire takes the lock at path, creating the file and its parent
// directories, and waits while another process holds it. A waiter writes one
// line to log that names the holder, and waits without a limit: the lock is
// released when its holder exits, so the line names the process to stop if it
// hangs. holder describes the new holder.
func Acquire(path, holder string, log io.Writer) (*Lock, error) {
	for {
		lock, err := openLock(path)
		if err != nil {
			return nil, err
		}
		err = unix.Flock(int(lock.file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			fmt.Fprintf(log, "waiting for %s, held by %s\n", path, holderOf(path))
			for {
				if err = unix.Flock(int(lock.file.Fd()), unix.LOCK_EX); !errors.Is(err, unix.EINTR) {
					break
				}
			}
		}
		if err != nil {
			lock.file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		// A holder that released the directory unlinked the file we waited
		// on. A lock on that orphan guards nothing, so take the lock again
		// on the file now at path.
		if !lock.isAt(path) {
			lock.file.Close()
			continue
		}
		return lock, lock.record(holder)
	}
}

// TryAcquire takes the lock at path if it is free and otherwise returns
// ErrLocked without waiting. A lock file that does not exist is not created:
// the directory it would guard is gone, and the result is fs.ErrNotExist.
func TryAcquire(path, holder string) (*Lock, error) {
	for {
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return nil, err
		}
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			file.Close()
			return nil, ErrLocked
		}
		if err != nil {
			file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		lock := &Lock{file}
		// The file may have been unlinked between the open and the lock.
		if !lock.isAt(path) {
			file.Close()
			continue
		}
		return lock, lock.record(holder)
	}
}

// isAt reports whether path still names the locked file.
func (l *Lock) isAt(path string) bool {
	held, err := l.file.Stat()
	if err != nil {
		return false
	}
	current, err := os.Stat(path)
	return err == nil && os.SameFile(held, current)
}

func openLock(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	// Not O_TRUNC: a waiter reads the holder's line until the lock is ours.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	return &Lock{file}, nil
}

func (l *Lock) record(holder string) error {
	if err := l.file.Truncate(0); err != nil {
		l.file.Close()
		return err
	}
	if _, err := l.file.WriteAt([]byte(holder+"\n"), 0); err != nil {
		l.file.Close()
		return err
	}
	return nil
}

// Release drops the lock. A process started with the lock's descriptor
// inherited keeps it held until that process exits too.
func (l *Lock) Release() error {
	return l.file.Close()
}

func holderOf(path string) string {
	data, err := os.ReadFile(path)
	if text := strings.TrimSpace(string(data)); err == nil && text != "" {
		return text
	}
	return "an unknown process"
}

// Hold runs argv with the lock at path held for as long as it, or anything it
// starts, runs: the process takes the lock, passes the open descriptor to
// argv, which replaces it, and names the descriptor in LockFDEnv. A command
// started by argv that runs Hold on the same path finds the descriptor and
// does not wait for the lock it already holds. Hold returns only when the
// command could not be started.
func Hold(path string, argv []string, log io.Writer) error {
	if len(argv) == 0 {
		return errors.New("no command to run under the lock")
	}
	program, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	env := os.Environ()
	if !Holds(path) {
		cwd, _ := os.Getwd()
		lock, err := Acquire(path, fmt.Sprintf("pid %d in %s: %s", os.Getpid(), cwd, strings.Join(argv, " ")), log)
		if err != nil {
			return err
		}
		// The descriptor of an opened file is close-on-exec, and a duplicate
		// is not. Both share one open file description, which holds the lock.
		fd, err := unix.FcntlInt(lock.file.Fd(), unix.F_DUPFD, 3)
		if err != nil {
			return err
		}
		env = append(withoutVariable(env, LockFDEnv), LockFDEnv+"="+strconv.Itoa(fd))
		// A directory whose lock is held is in use, whether or not the command
		// writes to it.
		_ = Touch(filepath.Dir(path))
	}
	return syscall.Exec(program, argv, env)
}

// Holds reports whether this process inherited the lock on the file at path,
// through the descriptor named in LockFDEnv.
func Holds(path string) bool {
	fd, err := strconv.Atoi(os.Getenv(LockFDEnv))
	if err != nil {
		return false
	}
	held, err := os.Stat("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return false
	}
	lock, err := os.Stat(path)
	return err == nil && os.SameFile(held, lock)
}

func withoutVariable(env []string, name string) []string {
	var kept []string
	for _, entry := range env {
		if !strings.HasPrefix(entry, name+"=") {
			kept = append(kept, entry)
		}
	}
	return kept
}
