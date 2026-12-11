package calculate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	// childArg is the argument the bot's binary is run with to be a calculation's child process
	childArg = "calculate-child"
	// MemoryLimit is how much memory a child may have for its data: Go's heap, and so everything a program
	// builds. Past it the child dies, and the program is said to have used too much.
	MemoryLimit = 256 << 20
	// cpuSeconds is how much CPU time a child may use. The parent's timeout comes first, unless the child is
	// starved of CPU.
	cpuSeconds = 15
	// Timeout is how long the parent waits for a child before it kills it
	Timeout = 10 * time.Second
	// maxChildOutputBytes is the most read of what a child writes. A response is far less: its texts are cut.
	maxChildOutputBytes = 256 << 10
	// MaxConcurrent is how many children may run at once. Each may have MemoryLimit, so together they may have
	// MaxConcurrent times it beyond the bot, however many people ask at once, in however many rooms.
	MaxConcurrent = 2
)

// maxWait is how long a program waits for one of the others to finish, when as many as may run at once are
// running. A variable so tests can shorten it.
var maxWait = 15 * time.Second

// slots holds a token for each child running
var slots = make(chan struct{}, MaxConcurrent)

// IsChild says whether this process was started to run a calculation. main checks it before anything else, and
// so do the TestMains of the packages whose tests run calculations, since a child is the binary running them.
func IsChild() bool {
	return len(os.Args) > 1 && os.Args[1] == childArg
}

// RunChild is the child process: it limits its own memory and CPU time, runs the request on its standard input,
// writes the response to its standard output, and exits. A program that goes past the memory limit kills it,
// which the parent tells from its standard error.
func RunChild() {
	if MemoryLimited {
		limit(syscall.RLIMIT_DATA, MemoryLimit)
	}
	limit(syscall.RLIMIT_CPU, cpuSeconds)
	// Should the machine, or the bot's container, run out of memory anyway, the kernel kills a calculation rather
	// than the bot. A process may raise its own score without privileges, and where it can't, the limits remain.
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)

	var req Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		fmt.Fprintln(os.Stderr, "calculate: can't read the request:", err)
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(Eval(req)); err != nil {
		fmt.Fprintln(os.Stderr, "calculate: can't write the response:", err)
		os.Exit(2)
	}
	os.Exit(0)
}

// limit sets one of the process's resource limits, soft and hard, or exits: a child without its limits mustn't run
func limit(resource int, value uint64) {
	if err := syscall.Setrlimit(resource, &syscall.Rlimit{Cur: value, Max: value}); err != nil {
		fmt.Fprintln(os.Stderr, "calculate: can't set a resource limit:", err)
		os.Exit(2)
	}
}

// childEnv is what a child gets of the bot's environment: nothing but what an end-to-end build needs to start, and
// where coverage goes. The bot's configuration holds secrets, which a calculation has no use for.
func childEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "SIIKABOT_E2E_") || strings.HasPrefix(kv, "GOCOVERDIR=") {
			env = append(env, kv)
		}
	}
	return env
}

// Run runs a program in a child process of the bot's own binary. A program that fails, or goes past a limit, is a
// response that says so; an error is a failure to run it at all, or a turn that ended before it did.
func Run(ctx context.Context, req Request) (Response, error) {
	exe, err := os.Executable()
	if err != nil {
		return Response{}, fmt.Errorf("can't find the bot's binary to run the calculation with: %w", err)
	}
	input, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}

	// Only so many children run at once. A program waits a while for its turn, which doesn't count against its
	// own time.
	wait := time.NewTimer(maxWait)
	defer wait.Stop()
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-wait.C:
		return Response{Outcome: OutcomeBusy, Error: fmt.Sprintf("%d calculations were already running, and none "+
			"finished within %s", MaxConcurrent, maxWait)}, nil
	case <-ctx.Done():
		return Response{}, fmt.Errorf("the calculation was stopped while it waited for its turn: %w", ctx.Err())
	}

	runCtx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, exe, childArg)
	cmd.Env = childEnv()
	cmd.Stdin = bytes.NewReader(input)
	stdout := &cappedBuffer{max: maxChildOutputBytes}
	stderr := &cappedBuffer{max: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	err = cmd.Run()
	switch {
	case ctx.Err() != nil:
		return Response{}, fmt.Errorf("the calculation was stopped: %w", ctx.Err())
	case runCtx.Err() != nil:
		return Response{Outcome: OutcomeTimeLimit, Error: fmt.Sprintf("the program took longer than %s", Timeout)}, nil
	case err != nil && outOfMemory(stderr.String()):
		return Response{Outcome: OutcomeMemoryLimit, Error: fmt.Sprintf("the program used more than the %d MB of memory it may",
			MemoryLimit>>20)}, nil
	case err != nil && killedBy(err, syscall.SIGXCPU, syscall.SIGKILL):
		return Response{Outcome: OutcomeTimeLimit, Error: "the program used more CPU time than it may"}, nil
	case err != nil:
		return Response{}, fmt.Errorf("the calculation's process failed: %w: %s", err, firstLine(stderr.String()))
	}

	var resp Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return Response{}, fmt.Errorf("can't read the calculation's response: %w", err)
	}
	return resp, nil
}

// outOfMemory says whether a child died of its memory limit, from what it wrote to its standard error. Go's
// runtime usually says "fatal error: runtime: out of memory", but when its own bookkeeping is what can't get
// memory, it can crash with a segmentation fault instead. A bug in the bot's code would be a panic, which says so.
func outOfMemory(stderr string) bool {
	if strings.Contains(stderr, "panic:") {
		return false
	}
	return strings.Contains(stderr, "out of memory") || strings.Contains(stderr, "cannot allocate memory") ||
		strings.HasPrefix(strings.TrimSpace(stderr), "SIGSEGV: segmentation violation")
}

// killedBy says whether a child was killed by one of the signals
func killedBy(err error, signals ...syscall.Signal) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return false
	}
	for _, s := range signals {
		if status.Signal() == s {
			return true
		}
	}
	return false
}

// firstLine is the first line of a text, for an error
func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// cappedBuffer keeps the first so many bytes written to it, and takes the rest without keeping it, so a child
// never blocks on a full pipe
type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
