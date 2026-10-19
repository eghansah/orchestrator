package nerdctl

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTailBufferBoundedAndKeepsTail(t *testing.T) {
	const max = 64
	tb := newTailBuffer(max)
	var all bytes.Buffer
	chunks := []int{1, 7, 63, 64, 65, 200, 3, 1000, 17}
	for i := 0; i < 2000; i++ {
		size := chunks[i%len(chunks)]
		p := bytes.Repeat([]byte{byte('a' + i%26)}, size)
		if _, err := tb.Write(p); err != nil {
			t.Fatal(err)
		}
		all.Write(p)
		if cap(tb.buf) > 2*max {
			t.Fatalf("after %d writes storage cap = %d, want <= %d", i+1, cap(tb.buf), 2*max)
		}
		want := all.Bytes()
		if len(want) > max {
			want = want[len(want)-max:]
		}
		if got := tb.String(); got != string(want) {
			t.Fatalf("after %d writes tail = %q, want %q", i+1, got, want)
		}
	}
}

func TestTailBufferConcurrentWriters(t *testing.T) {
	tb := newTailBuffer(128)
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(b byte) {
			defer wg.Done()
			for i := 0; i < 5000; i++ {
				_, _ = tb.Write(bytes.Repeat([]byte{b}, 1+i%40))
			}
		}(byte('x' + w))
	}
	wg.Wait()
	if got := len(tb.String()); got != 128 {
		t.Fatalf("tail length = %d, want 128", got)
	}
}

// fakeNerdctl writes a shell script standing in for nerdctl. It appends each
// invocation's arguments to log; "run" behaves per mode.
func fakeNerdctl(t *testing.T, mode string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "$@" >> "` + log + `"
for a in "$@"; do
  case "$a" in
    run)
      case "` + mode + `" in
        noisy) head -c 8000000 /dev/zero | tr '\0' 'x'; echo "THE-END" >&2; exit 3 ;;
        ok)    echo hello; exit 0 ;;
        hang)  exec sleep 30 ;;
      esac ;;
    rm) exit 0 ;;
  esac
done
`
	bin = filepath.Join(dir, "nerdctl")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func calls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunCronJobNoisyOutputKeepsTailAndExitCode(t *testing.T) {
	bin, _ := fakeNerdctl(t, "noisy")
	c := &Client{binary: bin, namespace: "test"}
	code, tail, _, timedOut, err := c.RunCronJob(context.Background(), "f1", "alpine", nil, nil, nil, false, "", 30*time.Second)
	if err != nil || timedOut {
		t.Fatalf("err = %v, timedOut = %v", err, timedOut)
	}
	if code != 3 {
		t.Errorf("exit code = %d, want 3", code)
	}
	if len(tail) != maxCronOutputTailBytes || !strings.HasSuffix(tail, "xTHE-END\n") {
		t.Errorf("tail len %d ends %q; want %d bytes ending in the stderr marker", len(tail), tail[max(0, len(tail)-20):], maxCronOutputTailBytes)
	}
}

func TestRunCronJobSuccess(t *testing.T) {
	bin, _ := fakeNerdctl(t, "ok")
	c := &Client{binary: bin, namespace: "test"}
	code, tail, _, timedOut, err := c.RunCronJob(context.Background(), "f1", "alpine", nil, nil, nil, false, "", 30*time.Second)
	if err != nil || timedOut || code != 0 || tail != "hello\n" {
		t.Fatalf("code=%d tail=%q timedOut=%v err=%v", code, tail, timedOut, err)
	}
}

func TestRunCronJobTimeoutRemovesContainer(t *testing.T) {
	bin, log := fakeNerdctl(t, "hang")
	c := &Client{binary: bin, namespace: "test"}
	start := time.Now()
	code, _, _, timedOut, err := c.RunCronJob(context.Background(), "f1", "alpine", nil, nil, nil, false, "", 300*time.Millisecond)
	if err != nil || !timedOut || code != -1 {
		t.Fatalf("code=%d timedOut=%v err=%v; want -1, true, nil", code, timedOut, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("timeout took %v to return", elapsed)
	}
	if !strings.Contains(calls(t, log), "rm -f cron-f1") {
		t.Errorf("no `rm -f cron-f1` after timeout; calls:\n%s", calls(t, log))
	}
}

func TestRunCronJobStartupError(t *testing.T) {
	c := &Client{binary: filepath.Join(t.TempDir(), "missing-nerdctl"), namespace: "test"}
	code, _, _, timedOut, err := c.RunCronJob(context.Background(), "f1", "alpine", nil, nil, nil, false, "", time.Second)
	if err == nil || timedOut || code != -1 {
		t.Fatalf("code=%d timedOut=%v err=%v; want -1, false, error", code, timedOut, err)
	}
}
