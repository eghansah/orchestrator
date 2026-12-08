package nerdctl

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// FollowLogs streams name's log output (stdout and stderr) into w until the
// container's log stream ends or ctx is cancelled. since limits the output to
// lines produced at or after that time. Each line is prefixed with its
// RFC 3339 timestamp.
func (c *Client) FollowLogs(ctx context.Context, name string, since time.Time, w io.Writer) error {
	if err := validateName(name); err != nil {
		return err
	}
	args := []string{"--namespace", c.namespace}
	if c.address != "" {
		args = append(args, "--address", c.address)
	}
	args = append(args, "logs", "--follow", "--timestamps",
		"--since", since.UTC().Format(time.RFC3339Nano), "--", name)

	cmd := exec.CommandContext(ctx, c.binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Kill the whole process group, and don't wait forever on a child that
	// keeps the output pipe open.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if c.address != "" {
		cmd.Env = append(os.Environ(), "CONTAINERD_ADDRESS="+c.address)
	}
	// The same writer for both makes os/exec serialize the writes.
	cmd.Stdout = w
	cmd.Stderr = w
	return cmd.Run()
}
