package nerdctl

import (
	"slices"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestWrapForEnvSecrets(t *testing.T) {
	image := imageCommand{Entrypoint: []string{"/entry.sh"}, Cmd: []string{"start"}}
	spec := types.ContainerSpec{Name: "a", Image: "img", Secrets: []types.ServiceSecret{
		{Name: "plain"}, {Name: "db", Env: "PGPASSWORD"},
	}}
	for _, tc := range []struct {
		command, want []string
	}{
		{nil, []string{"/entry.sh", "start"}},
		{[]string{"worker", "-v"}, []string{"/entry.sh", "worker", "-v"}},
	} {
		spec.Command = tc.command
		args := append([]string{"run", "-d", "img"}, tc.command...)
		got, err := wrapForEnvSecrets(args, 2, "/h/envexec", image, spec)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{"run", "-d", "-v", "/h/envexec:" + helperMount + ":ro", "--entrypoint", helperMount,
			"img", "PGPASSWORD=/run/secrets/db", "--"}, tc.want...)
		if !slices.Equal(got, want) {
			t.Errorf("command %q:\n got %q\nwant %q", tc.command, got, want)
		}
		if got[2+envWrapFlags] != "img" {
			t.Errorf("envWrapFlags does not point at the image: %q", got)
		}
	}
	spec.Command = nil
	if _, err := wrapForEnvSecrets([]string{"run", "img"}, 1, "/h", imageCommand{}, spec); err == nil {
		t.Error("an image with no command was accepted")
	}
}

func TestServiceWrap(t *testing.T) {
	image := imageCommand{Entrypoint: []string{"/entry.sh"}, Cmd: []string{"start", "$HOME"}}
	for name, tc := range map[string]struct {
		service map[string]any
		want    []any
	}{
		"image defaults": {map[string]any{}, []any{"/entry.sh", "start", "$$HOME"}},
		"command list":   {map[string]any{"command": []any{"run", "${MODE}"}}, []any{"/entry.sh", "run", "${MODE}"}},
		"command string": {map[string]any{"command": `run "two words"`}, []any{"/entry.sh", "run", "two words"}},
		"entrypoint":     {map[string]any{"entrypoint": []any{"/mine"}}, []any{"/mine"}},
		"both":           {map[string]any{"entrypoint": "/mine -x", "command": []any{"y"}}, []any{"/mine", "-x", "y"}},
	} {
		wrap := serviceWrap{helper: "/h/envexec", image: image, vars: []string{"DB=/run/secrets/db"}}
		if err := wrap.apply(tc.service); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := append([]any{"DB=/run/secrets/db", "--"}, tc.want...)
		if got := tc.service["command"].([]any); !slices.Equal(got, want) {
			t.Errorf("%s: command %q, want %q", name, got, want)
		}
		if got := tc.service["entrypoint"].([]any); !slices.Equal(got, []any{helperMount}) {
			t.Errorf("%s: entrypoint %q", name, got)
		}
	}
	for _, command := range []string{"a && b", "run $MODE", "a # b"} {
		if err := (serviceWrap{image: image}).apply(map[string]any{"command": command}); err == nil {
			t.Errorf("%q: accepted", command)
		}
	}
}
