package main

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadMasked(t *testing.T) {
	for _, tc := range []struct {
		name, in, want, echo string
		err                  error
	}{
		{name: "one star per character", in: "a1+/=\r", want: "a1+/=", echo: "*****"},
		{name: "backspace", in: "abx\x7fc\r", want: "abc", echo: "***\b \b*"},
		{name: "clear line", in: "ab\x15c\r", want: "c", echo: "**\b \b\b \b*"},
		{name: "arrow keys ignored", in: "a\x1b[Db\r", want: "ab", echo: "**"},
		{name: "pasted spaces trimmed", in: " ab \r", want: "ab", echo: "****"},
		{name: "ctrl-c", in: "ab\x03", err: errInterrupted, echo: "**"},
		{name: "ctrl-d on empty line", in: "\x04", err: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var echo strings.Builder
			got, err := readMasked(strings.NewReader(tc.in), &echo)
			if !errors.Is(err, tc.err) || got != tc.want || echo.String() != tc.echo {
				t.Fatalf("got %q, echo %q, err %v", got, echo.String(), err)
			}
		})
	}
}
