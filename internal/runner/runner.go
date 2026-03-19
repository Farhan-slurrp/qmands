package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type Mode string

const (
	ModeShared   Mode = "shared"
	ModeIsolated Mode = "isolated"
)

type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("command exited with code %d", e.Code)
}

type IsolatedRunner struct {
	shell string
}

func NewIsolatedRunner(shell string) *IsolatedRunner {
	return &IsolatedRunner{shell: shell}
}

func (r *IsolatedRunner) Execute(ctx context.Context, command string, emit func(string)) error {
	cmd := exec.CommandContext(ctx, r.shell, "-lc", command)
	writer := &streamWriter{emit: emit}
	cmd.Stdout = writer
	cmd.Stderr = writer

	err := cmd.Run()
	if err == nil {
		return nil
	}

	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &ExitError{Code: exitErr.ExitCode()}
	}

	return err
}

type streamWriter struct {
	emit func(string)
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.emit(string(p))
	return len(p), nil
}

type SharedShellRunner struct {
	mu      sync.Mutex
	execMu  sync.Mutex
	writeMu sync.Mutex
	shell   string
	cmd     *exec.Cmd
	ptyFile *os.File
	seq     uint64
}

func NewSharedShellRunner(shell string) *SharedShellRunner {
	return &SharedShellRunner{shell: shell}
}

func (r *SharedShellRunner) Execute(ctx context.Context, command string, emit func(string)) error {
	r.execMu.Lock()
	defer r.execMu.Unlock()

	r.mu.Lock()
	if err := r.ensureShell(); err != nil {
		r.mu.Unlock()
		return err
	}
	ptyFile := r.ptyFile
	r.mu.Unlock()

	id := atomic.AddUint64(&r.seq, 1)
	marker := fmt.Sprintf("\n__QMANDS_EXIT_%d:", id)
	endMarker := "__\n"

	if err := setPTYEcho(ptyFile, false); err != nil {
		return err
	}

	wrapped := fmt.Sprintf("{ %s; }; printf '\\n__QMANDS_EXIT_%d:%%d__\\n' \"$?\"", command, id)
	r.writeMu.Lock()
	_, err := io.WriteString(ptyFile, wrapped+"\n")
	r.writeMu.Unlock()
	if err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_, _ = ptyFile.Write([]byte{3})
			time.Sleep(150 * time.Millisecond)
			r.mu.Lock()
			r.killShellLocked()
			r.mu.Unlock()
		case <-done:
		}
	}()

	buf := make([]byte, 4096)
	pending := ""

	for {
		n, readErr := ptyFile.Read(buf)
		if n > 0 {
			pending += string(buf[:n])
			for {
				start := strings.Index(pending, marker)
				if start == -1 {
					keep := overlapSuffixPrefix(pending, marker)
					if len(pending)-keep > 0 {
						emit(pending[:len(pending)-keep])
					}
					pending = pending[len(pending)-keep:]
					break
				}

				if start > 0 {
					emit(pending[:start])
				}
				pending = pending[start+len(marker):]

				end := strings.Index(pending, endMarker)
				if end == -1 {
					pending = marker + pending
					break
				}

				codeStr := strings.TrimSpace(strings.Trim(pending[:end], "\r\n"))
				pending = pending[end+len(endMarker):]
				code, parseErr := strconv.Atoi(codeStr)
				if parseErr != nil {
					emit(marker + codeStr + endMarker)
					continue
				}

				if pending != "" {
					emit(pending)
					pending = ""
				}

				close(done)
				if ctx.Err() == context.Canceled {
					return context.Canceled
				}
				if code != 0 {
					return &ExitError{Code: code}
				}
				return nil
			}
		}

		if readErr != nil {
			if isNonBlockingErr(readErr) {
				time.Sleep(25 * time.Millisecond)
				continue
			}

			close(done)
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			if pending != "" {
				emit(pending)
			}
			return readErr
		}
	}
}

func (r *SharedShellRunner) SendInput(input string) error {
	r.mu.Lock()
	ptyFile := r.ptyFile
	r.mu.Unlock()

	if ptyFile == nil {
		return errors.New("shared shell not running")
	}

	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	_, err := io.WriteString(ptyFile, input)
	return err
}

func (r *SharedShellRunner) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cmd == nil {
		return nil
	}

	if r.ptyFile != nil {
		_, _ = io.WriteString(r.ptyFile, "exit\n")
		_ = r.ptyFile.Close()
	}
	err := r.cmd.Wait()
	r.cmd = nil
	r.ptyFile = nil
	return err
}

func (r *SharedShellRunner) ensureShell() error {
	if r.cmd != nil {
		return nil
	}

	cmd := exec.Command(r.shell, "-s")
	cmd.Env = os.Environ()

	f, err := pty.Start(cmd)
	if err != nil {
		return err
	}

	if err := setPTYEcho(f, false); err != nil {
		_ = f.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}

	if err := initializeSharedShell(f); err != nil {
		_ = f.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}

	r.cmd = cmd
	r.ptyFile = f
	_ = unix.SetNonblock(int(f.Fd()), true)
	return nil
}

func (r *SharedShellRunner) killShellLocked() {
	if r.ptyFile != nil {
		_ = r.ptyFile.Close()
		r.ptyFile = nil
	}
	if r.cmd != nil {
		if r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		_ = r.cmd.Wait()
		r.cmd = nil
	}
}

func setPTYEcho(f *os.File, enabled bool) error {
	termios, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	if err != nil {
		return err
	}
	if enabled {
		termios.Lflag |= unix.ECHO
	} else {
		termios.Lflag &^= unix.ECHO
	}
	return unix.IoctlSetTermios(int(f.Fd()), unix.TIOCSETA, termios)
}

func initializeSharedShell(f *os.File) error {
	const readyToken = "\x1d__QMANDS_READY__\x1e"
	init := "stty -echo 2>/dev/null; unset PROMPT_COMMAND 2>/dev/null; export PS1= PROMPT= RPROMPT=; printf '\\035__QMANDS_READY__\\036'\n"

	if _, err := io.WriteString(f, init); err != nil {
		return err
	}

	buf := make([]byte, 2048)
	pending := ""
	deadline := time.Now().Add(3 * time.Second)

	for {
		_ = f.SetReadDeadline(deadline)
		n, err := f.Read(buf)
		if n > 0 {
			pending += string(buf[:n])
			if strings.Contains(pending, readyToken) {
				_ = f.SetReadDeadline(time.Time{})
				return nil
			}
			if len(pending) > 8192 {
				pending = pending[len(pending)-1024:]
			}
		}
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return errors.New("timed out initializing shared shell")
			}
			return err
		}
	}
}

func isNonBlockingErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrClosed) {
		return false
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, os.ErrDeadlineExceeded)
}

func overlapSuffixPrefix(s, prefix string) int {
	maxCheck := len(prefix) - 1
	if maxCheck > len(s) {
		maxCheck = len(s)
	}
	for n := maxCheck; n > 0; n-- {
		if strings.HasSuffix(s, prefix[:n]) {
			return n
		}
	}
	return 0
}
