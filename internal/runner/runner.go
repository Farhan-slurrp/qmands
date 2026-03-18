package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/creack/pty"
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
	shell   string
	cmd     *exec.Cmd
	ptyFile *os.File
	reader  *bufio.Reader
	seq     uint64
}

func NewSharedShellRunner(shell string) *SharedShellRunner {
	return &SharedShellRunner{shell: shell}
}

func (r *SharedShellRunner) Execute(ctx context.Context, command string, emit func(string)) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.ensureShell(); err != nil {
		return err
	}

	id := atomic.AddUint64(&r.seq, 1)
	marker := fmt.Sprintf("__QMANDS_EXIT_%d__", id)

	wrapped := fmt.Sprintf("{ %s; }; __qmands_status=$?; printf '%s:%%d\\n' \"$__qmands_status\"", command, marker)
	if _, err := io.WriteString(r.ptyFile, wrapped+"\n"); err != nil {
		return err
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_, _ = r.ptyFile.Write([]byte{3})
		case <-done:
		}
	}()

	for {
		line, err := r.reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, marker+":") {
				close(done)
				code, parseErr := strconv.Atoi(strings.TrimPrefix(trimmed, marker+":"))
				if parseErr != nil {
					return parseErr
				}
				if ctx.Err() == context.Canceled {
					return context.Canceled
				}
				if code != 0 {
					return &ExitError{Code: code}
				}
				return nil
			}
			emit(line)
		}

		if err != nil {
			close(done)
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			return err
		}
	}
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
	r.reader = nil
	return err
}

func (r *SharedShellRunner) ensureShell() error {
	if r.cmd != nil {
		return nil
	}

	cmd := exec.Command(r.shell, "-i")
	cmd.Env = append(os.Environ(), "PS1=", "PROMPT_COMMAND=")

	f, err := pty.Start(cmd)
	if err != nil {
		return err
	}

	r.cmd = cmd
	r.ptyFile = f
	r.reader = bufio.NewReader(f)
	return nil
}
