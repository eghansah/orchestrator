package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

var errInterrupted = errors.New("interrupted")

// promptMasked asks for a secret on the terminal, showing one * per character.
func promptMasked(prompt string) (string, error) {
	fd := int(os.Stdin.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() { _ = term.Restore(fd, state) }()
	// The prompt goes to stderr so that --json output stays clean.
	fmt.Fprint(os.Stderr, prompt)
	// Raw mode does not turn \n into \r\n.
	defer fmt.Fprint(os.Stderr, "\r\n")
	return readMasked(os.Stdin, os.Stderr)
}

// readMasked reads one line from a terminal in raw mode, echoing * to echo.
func readMasked(in io.Reader, echo io.Writer) (string, error) {
	var line []byte
	erase := func(n int) { _, _ = io.WriteString(echo, strings.Repeat("\b \b", n)) }
	b := make([]byte, 1)
	escape := 0 // 1 after ESC, 2 inside ESC [ … (arrow keys and the like)
	for {
		if _, err := in.Read(b); err != nil {
			return "", err
		}
		c := b[0]
		switch {
		case escape == 1:
			escape = 0
			if c == '[' || c == 'O' {
				escape = 2
			}
		case escape == 2:
			if c >= 0x40 && c <= 0x7e {
				escape = 0
			}
		case c == 0x1b:
			escape = 1
		case c == '\r' || c == '\n':
			return strings.TrimSpace(string(line)), nil
		case c == 3: // Ctrl-C
			return "", errInterrupted
		case c == 4 && len(line) == 0: // Ctrl-D
			return "", io.EOF
		case c == 0x7f || c == '\b':
			if len(line) > 0 {
				line = line[:len(line)-1]
				erase(1)
			}
		case c == 0x15: // Ctrl-U
			erase(len(line))
			line = line[:0]
		case c >= 0x20 && c < 0x7f: // unseal keys are plain ASCII
			line = append(line, c)
			_, _ = io.WriteString(echo, "*")
		}
	}
}
