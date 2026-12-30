package main

// The same binary is the env helper: copied out of this image and run as a
// container's entrypoint under the name envexec, it loads secret files into
// environment variables and then becomes the image's own command.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const helperName = "envexec"

// installHelper copies this program to dir/envexec.
func installHelper(dir string) (err error) {
	src, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(dir, helperName), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o500)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	// Set after writing, so the umask does not narrow it: any user in the app
	// container has to run it, and so to search the directory.
	if err := dst.Chmod(0o555); err != nil {
		return err
	}
	return os.Chmod(dir, 0o755)
}

// envExec reads "VAR=FILE ... -- COMMAND ARG..." and returns the program to
// run with its arguments and environment. Its errors name files, never values.
func envExec(args, environ []string) (path string, argv, env []string, err error) {
	env = environ
	for len(args) > 0 && args[0] != "--" {
		name, file, ok := strings.Cut(args[0], "=")
		if !ok || name == "" || file == "" {
			return "", nil, nil, fmt.Errorf("expected VAR=FILE, got %q", args[0])
		}
		value, err := os.ReadFile(file)
		if err != nil {
			return "", nil, nil, fmt.Errorf("read the secret for %s: %w", name, err)
		}
		if strings.ContainsRune(string(value), 0) {
			return "", nil, nil, fmt.Errorf("the secret for %s holds a zero byte, which an environment variable cannot", name)
		}
		env = setEnv(env, name, string(value))
		args = args[1:]
	}
	if len(args) < 2 {
		return "", nil, nil, errors.New("no command to run")
	}
	argv = args[1:]
	path, err = exec.LookPath(argv[0])
	if err != nil {
		return "", nil, nil, err
	}
	return path, argv, env, nil
}

// setEnv replaces name in env, so that a value from the image cannot win.
func setEnv(env []string, name, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); k != name {
			out = append(out, e)
		}
	}
	return append(out, name+"="+value)
}

func runHelper() {
	path, argv, env, err := envExec(os.Args[1:], os.Environ())
	if err == nil {
		err = syscall.Exec(path, argv, env)
	}
	fmt.Fprintln(os.Stderr, "envexec:", err)
	os.Exit(127)
}
