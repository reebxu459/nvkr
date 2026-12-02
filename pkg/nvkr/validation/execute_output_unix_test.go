// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package validation

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dsx-ai-factory/nvkr/pkg/nvkr/pipeline"
)

const (
	closedReaderHelper = "NVKR_VALIDATION_CLOSED_READER_ROOT"
	hostSIGPIPEHelper  = "NVKR_VALIDATION_HOST_SIGPIPE_ROOT"
)

// A suite whose output write to standard error is still stalled leaves the
// host's own SIGPIPE behavior alone: a broken standard output still ends a
// host that does not handle SIGPIPE, as it would without the suite.
func TestExecuteLeavesHostSIGPIPEAlone(t *testing.T) {
	if root := os.Getenv(hostSIGPIPEHelper); root != "" {
		runHostSIGPIPEHelper(t, root)
		return
	}
	root := t.TempDir()
	stalled := stalledPipe(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExecuteLeavesHostSIGPIPEAlone$", "-test.count=1")
	cmd.Env = append(os.Environ(), hostSIGPIPEHelper+"="+root)
	cmd.Stderr = stalled
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The helper reports that its suite returned with its standard error still
	// stalled; then its standard output reader goes away.
	// The helper's suite was canceled while its output write was blocked.
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if line != "returned execution-error\n" {
		t.Fatalf("helper reported %q", line)
	}
	_ = stdout.Close()
	_ = stdin.Close()
	err = cmd.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("helper ended with %v after %q", err, line)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGPIPE {
		recorded, _ := os.ReadFile(filepath.Join(root, "recorded"))
		t.Fatalf("helper ended with %v, want SIGPIPE; recorded %q", exitErr.ProcessState, recorded)
	}
}

// runHostSIGPIPEHelper runs one interpreted suite whose output stalls on this
// process's standard error, then writes to its own broken standard output.
func runHostSIGPIPEHelper(t *testing.T, root string) {
	bound, _ := boundFixture(t, preparedFixture(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := &fakeExecutor{t: t, cancel: cancel, outputGrace: 10 * time.Millisecond}
	stallThenCancel(fake, cancel)
	result, _ := bound.execute(ctx, "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: filepath.Join(root, "workspaces"), Stdout: os.Stderr, Stderr: os.Stderr}, fake.executor())
	_, _ = io.WriteString(os.Stdout, "returned "+string(result.Status)+"\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	for range 100 {
		_, _ = io.WriteString(os.Stdout, "host output\n")
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(root, "recorded"), []byte("survived a broken standard output"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The CLI passes its standard error for both suite streams. With an
// interpreter, this process copies the suite's output there itself, so a log
// reader that goes away must not kill it before cleanup.
func TestExecuteSurvivesClosedOutputReader(t *testing.T) {
	if root := os.Getenv(closedReaderHelper); root != "" {
		runClosedReaderHelper(t, root)
		return
	}
	root := t.TempDir()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestExecuteSurvivesClosedOutputReader$", "-test.count=1")
	var stdout bytes.Buffer
	cmd.Env = append(os.Environ(), closedReaderHelper+"="+root)
	cmd.Stdout, cmd.Stderr = &stdout, writer
	err = cmd.Run()
	_ = writer.Close()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("helper ended with %v; output: %s", exitErr.ProcessState, stdout.String())
		}
		t.Fatal(err)
	}
	recorded, err := os.ReadFile(filepath.Join(root, "recorded"))
	if err != nil {
		t.Fatalf("helper recorded no execution: %v; output: %s", err, stdout.String())
	}
	if !strings.Contains(string(recorded), "cleanup=complete") {
		t.Fatalf("execution %s", recorded)
	}
	requireEmptyRoot(t, filepath.Join(root, "workspaces"))
}

// runClosedReaderHelper runs one interpreted suite whose output goes to this
// process's standard error, which the parent made a pipe without a reader.
func runClosedReaderHelper(t *testing.T, root string) {
	bound, _ := boundFixture(t, preparedFixture(t))
	fake := &fakeExecutor{t: t}
	fake.output = func(command pipeline.IsolatedCommand) string {
		if command.Offline {
			return strings.Repeat("x", 1<<16) + fixtureTestOutput
		}
		return ""
	}
	workspaces := filepath.Join(root, "workspaces")
	result, _ := bound.execute(t.Context(), "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: workspaces, Stdout: os.Stderr, Stderr: os.Stderr}, fake.executor())
	record := "status=" + string(result.Status) + " cleanup=" + string(result.Cleanup)
	if err := os.WriteFile(filepath.Join(root, "recorded"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(os.Stdout, record+"\n")
}

const abandonedWriteHelper = "NVKR_VALIDATION_ABANDONED_WRITE_ROOT"

// A write abandoned on standard error after a suite returned stays covered by
// the SIGPIPE handling until it ends, so a log reader that goes away later
// does not kill this process.
func TestExecuteSurvivesReaderClosedAfterAbandonedWrite(t *testing.T) {
	if root := os.Getenv(abandonedWriteHelper); root != "" {
		runAbandonedWriteHelper(t, root)
		return
	}
	root := t.TempDir()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExecuteSurvivesReaderClosedAfterAbandonedWrite$", "-test.count=1")
	cmd.Env = append(os.Environ(), abandonedWriteHelper+"="+root)
	cmd.Stderr = writer
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	// The helper reports that its suite returned with a write still blocked
	// on standard error; only then does the log reader go away.
	// The helper's suite was canceled while its output write was blocked.
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if line != "returned execution-error\n" {
		t.Fatalf("helper reported %q", line)
	}
	_ = reader.Close()
	_ = stdin.Close()
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper ended with %v after %q", err, line)
	}
	recorded, err := os.ReadFile(filepath.Join(root, "recorded"))
	if err != nil {
		t.Fatalf("helper did not survive: %v", err)
	}
	if !strings.Contains(string(recorded), "status=execution-error cleanup=complete") {
		t.Fatalf("execution %s", recorded)
	}
}

// runAbandonedWriteHelper runs one interpreted suite whose output stalls on
// this process's standard error, then waits for the parent to close its
// reader, which fails the abandoned write with EPIPE.
func runAbandonedWriteHelper(t *testing.T, root string) {
	bound, _ := boundFixture(t, preparedFixture(t))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := &fakeExecutor{t: t, cancel: cancel, outputGrace: 10 * time.Millisecond}
	stallThenCancel(fake, cancel)
	result, _ := bound.execute(ctx, "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: filepath.Join(root, "workspaces"), Stdout: os.Stderr, Stderr: os.Stderr}, fake.executor())
	_, _ = io.WriteString(os.Stdout, "returned "+string(result.Status)+"\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	// The abandoned write fails once the reader is gone.
	time.Sleep(500 * time.Millisecond)
	record := "status=" + string(result.Status) + " cleanup=" + string(result.Cleanup)
	if err := os.WriteFile(filepath.Join(root, "recorded"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
}

// realTestCommand runs the suite's test command as a real child process that
// writes more than a pipe buffers, as the container runtime client does, so
// its output reaches the forwarding writer through os/exec's copy.
func realTestCommand(fake *fakeExecutor, waitDelay time.Duration, started func(), args ...string) suiteExecutor {
	x := fake.executor()
	x.run = func(ctx context.Context, command pipeline.IsolatedCommand, stdout, stderr io.Writer) error {
		if !command.Offline {
			return fake.run(ctx, command, stdout, stderr)
		}
		// A direct child, as the runtime client is, so SIGPIPE ends it rather
		// than a shell turning it into an exit status. WaitDelay stands in for
		// the isolated command's own.
		child := exec.CommandContext(ctx, args[0], args[1:]...)
		child.Stdout, child.Stderr, child.WaitDelay = stdout, stderr, waitDelay
		if err := child.Start(); err != nil {
			return err
		}
		started()
		return child.Wait()
	}
	return x
}

// Through a real command boundary, with one writer for both streams as the
// CLI passes them, a stalled or closed log reader ends the suite as an
// execution error with its workspace removed.
func TestExecuteForwardsThroughARealCommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed bool
	}{{"stalled-reader", false}, {"closed-reader", true}} {
		t.Run(tc.name, func(t *testing.T) {
			bound, _ := boundFixture(t, preparedFixture(t))
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close(); _ = writer.Close() }()
			if tc.closed {
				_ = reader.Close()
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			fake := &fakeExecutor{t: t, outputGrace: 10 * time.Millisecond}
			// Cancel once the child is writing into the stalled pipe.
			var reached atomic.Bool
			started := func() {
				reached.Store(true)
				if !tc.closed {
					time.AfterFunc(200*time.Millisecond, cancel)
				}
			}
			root := t.TempDir()
			result, err := bound.execute(ctx, "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: root, Stdout: writer, Stderr: writer}, realTestCommand(fake, 5*time.Second, started, "head", "-c", "4194304", "/dev/zero"))
			if !reached.Load() {
				t.Fatal("the test command never started")
			}
			if err == nil || result.Status != StatusExecutionError || result.Cleanup != CleanupComplete || result.Interpreter != "" {
				t.Fatalf("execution %+v, %v", result, err)
			}
			if ctx.Err() != nil && tc.closed {
				t.Fatal("a closed reader held the suite until its deadline")
			}
			requireEmptyRoot(t, root)
		})
	}
}

// A reader that pauses as the command exits, past the isolated command's
// WaitDelay, still receives everything, and the suite passes: the command
// writes to this process's own pipes, so os/exec has no copy to cut off.
func TestExecutePassesWhenTheReaderPausesAtExit(t *testing.T) {
	bound, _ := boundFixture(t, preparedFixture(t))
	report := filepath.Join(t.TempDir(), "report")
	padding := strings.Repeat("padding line that is not an event\n", 4096)
	if err := os.WriteFile(report, []byte(padding+fixtureTestOutput), 0o600); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	read := make(chan int, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		n, _ := io.Copy(io.Discard, reader)
		read <- int(n)
	}()
	fake := &fakeExecutor{t: t}
	result, err := bound.execute(t.Context(), "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: t.TempDir(), Stdout: writer, Stderr: writer}, realTestCommand(fake, 500*time.Millisecond, func() {}, "cat", report))
	if err != nil || result.Status != StatusPassed {
		t.Fatalf("execution %+v, %v", result, err)
	}
	_ = writer.Close()
	if n := <-read; n != len(padding)+len(fixtureTestOutput) {
		t.Fatalf("the reader received %d bytes", n)
	}
}

// Output the destination refused is an execution error even when the command
// exited 0: the report was not delivered, so it is not interpreted.
func TestExecuteReportsUndeliveredOutput(t *testing.T) {
	bound, _ := boundFixture(t, preparedFixture(t))
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	_ = reader.Close()
	root := t.TempDir()
	// The fake's small report fits in the pipe, so the command exits 0 before
	// the copy finds the reader gone.
	result, err := bound.execute(t.Context(), "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: root, Stdout: writer, Stderr: writer}, (&fakeExecutor{t: t}).executor())
	if err == nil || result.Status != StatusExecutionError || result.Interpreter != "" || !strings.Contains(result.Reason, "output delivered") {
		t.Fatalf("execution %+v, %v", result, err)
	}
	requireEmptyRoot(t, root)
}

// A process the command leaves behind holding its output pipe cannot hold the
// suite past cancellation by more than the stall grace.
func TestExecuteReleasesOutputHeldAfterExit(t *testing.T) {
	bound, _ := boundFixture(t, preparedFixture(t))
	sink, _ := drainedPipe(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fake := &fakeExecutor{t: t, outputGrace: 10 * time.Millisecond}
	started := func() { time.AfterFunc(100*time.Millisecond, cancel) }
	done := make(chan SuiteExecution, 1)
	go func() {
		result, _ := bound.execute(ctx, "nvke/nvkectl/contract", ExecuteOptions{WorkspaceRoot: t.TempDir(), Stdout: sink, Stderr: sink}, realTestCommand(fake, 5*time.Second, started, "sh", "-c", "sleep 30 & exit 0"))
		done <- result
	}()
	select {
	case result := <-done:
		if result.Status != StatusExecutionError {
			t.Fatalf("execution %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("output held by a leftover process kept the suite running")
	}
}
