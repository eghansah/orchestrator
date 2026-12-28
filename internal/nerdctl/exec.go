package nerdctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"syscall"
)

// maxExecOutput bounds each of a command's output streams, keeping the newest
// bytes, so that both fit in one reply.
const maxExecOutput = 1 << 20

var execFailed = regexp.MustCompile(`time="[^"\n]*" level=fatal msg="exec failed with exit code (\d+)"\n?$`)

// ExecResult is the outcome of a command run inside a container.
type ExecResult struct {
	Stdout, Stderr []byte
	ExitCode       int
	Truncated      bool
}

// Exec runs command in the running container name, giving it stdin. A command
// that exits non-zero is a result, not an error. nerdctl's own failures, such
// as a container that is not running, arrive the same way, with its message on
// Stderr.
func (c *Client) Exec(ctx context.Context, name string, command []string, stdin []byte) (ExecResult, error) {
	var res ExecResult
	if err := validateName(name); err != nil {
		return res, err
	}
	if len(command) == 0 {
		return res, errors.New("no command")
	}
	args := []string{"--namespace", c.namespace}
	if c.address != "" {
		args = append(args, "--address", c.address)
	}
	args = append(args, "exec")
	if len(stdin) > 0 {
		args = append(args, "-i")
	}
	args = append(append(args, name), command...)
	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if c.address != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+c.address)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	stdout, stderr := newExecOutput(), newExecOutput()
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return res, fmt.Errorf("command did not finish in time (it may still be running in the container): %w", ctx.Err())
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return res, fmt.Errorf("run nerdctl exec: %w", err)
	}
	res = ExecResult{Stdout: stdout.data(), Stderr: stderr.data(),
		Truncated: stdout.written > maxExecOutput || stderr.written > maxExecOutput}
	if exit != nil {
		res.ExitCode = exit.ExitCode()
		// Some nerdctl versions exit 1 for any failed command and give its
		// code only in a last log line.
		if m := execFailed.FindSubmatchIndex(res.Stderr); m != nil && res.ExitCode == 1 {
			res.ExitCode, _ = strconv.Atoi(string(res.Stderr[m[2]:m[3]]))
			res.Stderr = res.Stderr[:m[0]]
		}
	}
	return res, nil
}

// execOutput keeps the newest bytes of one stream and counts all of them.
type execOutput struct {
	*tailBuffer
	written int
}

func (o *execOutput) Write(p []byte) (int, error) {
	o.written += len(p)
	return o.tailBuffer.Write(p)
}

func newExecOutput() *execOutput { return &execOutput{tailBuffer: newTailBuffer(maxExecOutput)} }

// data is the retained output; the buffer may hold up to twice the limit.
func (o *execOutput) data() []byte { return o.buf[max(0, len(o.buf)-maxExecOutput):] }
