package nerdctl

// Env delivery for compose services: the helper becomes the service's
// entrypoint, followed by the command the service would have run. See
// env_secrets.go.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/google/shlex"

	"github.com/eghansah/orchestrator/pkg/types"
)

type serviceWrap struct {
	helper string // on the host
	image  imageCommand
	vars   []string // VAR=FILE
}

// stackWraps reads what each service with a variable-delivered secret needs to
// be wrapped. composeYAML is the file about to be run.
func (c *Client) stackWraps(ctx context.Context, spec types.ComposeStackSpec, composeYAML string, declared map[string][]types.ServiceSecret) (map[string]serviceWrap, error) {
	out := map[string]serviceWrap{}
	if !types.EnvSecrets(spec.Secrets) {
		return out, nil
	}
	services, err := types.ComposeServices(composeYAML)
	if err != nil {
		return nil, err
	}
	for name, secrets := range declared {
		var wrap serviceWrap
		for _, s := range secrets {
			if s.Env != "" {
				wrap.vars = append(wrap.vars, s.Env+"="+path.Join("/run/secrets", s.Name))
			}
		}
		if len(wrap.vars) == 0 {
			continue
		}
		image := services[name].Image
		if image == "" || strings.Contains(image, "$") {
			return nil, fmt.Errorf("service %q: delivery as an environment variable needs an image named literally", name)
		}
		if wrap.image, err = c.imageCommand(ctx, image); err != nil {
			return nil, err
		}
		out[name] = wrap
	}
	return out, nil
}

// apply rewrites svc's entrypoint and command. What the file itself says is
// kept as written, so that compose still substitutes its variables; what comes
// from the image is escaped, so that it does not.
func (w serviceWrap) apply(svc map[string]any) error {
	entrypoint, hasEntrypoint, err := composeWords(svc, "entrypoint")
	if err != nil {
		return err
	}
	command, hasCommand, err := composeWords(svc, "command")
	if err != nil {
		return err
	}
	// Compose's rule: replacing the entrypoint also drops the image's Cmd.
	if !hasEntrypoint {
		entrypoint = literal(w.image.Entrypoint)
		if !hasCommand {
			command = literal(w.image.Cmd)
		}
	}
	run := slices.Concat(entrypoint, command)
	if len(run) == 0 {
		return errors.New("neither the service nor its image names a command to run")
	}
	svc["entrypoint"] = []any{helperMount}
	svc["command"] = slices.Concat(literal(w.vars), []any{"--"}, run)
	svc["volumes"] = append(svcVolumeEntries(svc), w.helper+":"+helperMount+":ro")
	return nil
}

func literal(words []string) []any {
	out := make([]any, len(words))
	for i, s := range words {
		out[i] = strings.ReplaceAll(s, "$", "$$")
	}
	return out
}

// composeWords reads entrypoint or command, a list or a string. A string is
// split only when splitting it cannot differ from what compose would do.
func composeWords(svc map[string]any, key string) ([]any, bool, error) {
	switch v := svc[key].(type) {
	case nil:
		return nil, false, nil
	case []any:
		return v, true, nil
	case string:
		if strings.ContainsAny(v, "$#\\;&|<>()`\n") {
			return nil, false, fmt.Errorf("write %s as a list to deliver a secret as an environment variable", key)
		}
		words, err := shlex.Split(v)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", key, err)
		}
		return literal(words), true, nil
	default:
		return nil, false, fmt.Errorf("%s must be a list or a string", key)
	}
}
