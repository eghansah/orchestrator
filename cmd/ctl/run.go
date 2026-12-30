package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/pkg/types"
)

// stringList implements flag.Value for repeatable flags (-e KEY=VAL -e KEY2=VAL2).
type stringList []string

func (sl *stringList) String() string     { return strings.Join(*sl, ",") }
func (sl *stringList) Set(v string) error { *sl = append(*sl, v); return nil }

func runContainerCmd(server string, args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	name := fs.String("name", "", "container name (required)")
	replicas := fs.Int("replicas", 1, "number of instances to run across nodes")
	cpus := fs.String("cpus", "", "CPU limit per instance, such as `0.5`; also reserved on the node")
	memory := fs.String("memory", "", "memory limit per instance, such as `256m` or 2g; also reserved on the node")
	restart := fs.String("restart", "always", "what to do when the container exits: `always|on-failure|never`")
	relocatable := fs.Bool("relocatable", false, "allow moving to another node when its node is lost, even with volumes")
	wait, timeout := waitFlags(fs)
	var ports, envs, volumes, labels, secrets, configs, workloadSecrets, globalSecrets stringList
	fs.Var(&workloadSecrets, "workload-secret", "mount this workload's own secret at /run/secrets/`NAME` (repeatable); set it with \"ctl secret set\"")
	fs.Var(&globalSecrets, "global-secret", "mount a global secret, as `[FILE=]NAME`, at /run/secrets/FILE (repeatable)")
	var secretEnvs stringList
	fs.Var(&secretEnvs, "secret-env", "also set a variable from a declared secret file, as `VAR=FILE` (repeatable)")
	secretOwner := fs.String("secret-owner", "", "make the secret files readable only by numeric `UID[:GID]`; default is any user in the container")
	fs.Var(&ports, "p", "container port to expose `PORT[/PROTO]` (repeatable); host port is auto-assigned")
	fs.Var(&envs, "e", "environment variable `KEY=VALUE` (repeatable)")
	fs.Var(&volumes, "v", "volume `SOURCE:TARGET[:ro]` (repeatable)")
	fs.Var(&labels, "l", "label `KEY=VALUE` (repeatable)")
	fs.Var(&secrets, "secret", "inject secret as env var `ENV_VAR=secret_name` (repeatable)")
	fs.Var(&configs, "config", "inject config value as env var `ENV_VAR=config_name` (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl run --name NAME [flags] IMAGE [COMMAND...]")
		fmt.Fprintln(os.Stderr, "  -v accepts SOURCE:TARGET[:ro] or secret:SECRET_NAME[:TARGET[:MODE]]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if *name == "" {
		fmt.Fprintln(os.Stderr, "error: --name is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "error: IMAGE is required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	image := fs.Arg(0)

	// Go's flag package stops at the first non-flag arg, so flags placed
	// after IMAGE (e.g. `ctl run --name foo nginx -p 80`) end up in the
	// trailing args.  Extract any -p/-e/-v/-l flags that landed there.
	rest := fs.Args()[1:]
	command := make([]string, 0, len(rest))
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		switch {
		case arg == "-p" || arg == "-e" || arg == "-v" || arg == "-l":
			if i+1 < len(rest) {
				switch arg {
				case "-p":
					ports = append(ports, rest[i+1])
				case "-e":
					envs = append(envs, rest[i+1])
				case "-v":
					volumes = append(volumes, rest[i+1])
				case "-l":
					labels = append(labels, rest[i+1])
				}
				i++ // skip the value
			}
		default:
			command = append(command, arg)
		}
	}

	portMappings, err := parsePorts(ports)
	if err != nil {
		die("parse ports: %v", err)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := submitCtx(*wait, *timeout)
	defer cancel()

	cpuMillis, err := types.ParseCPUs(*cpus)
	if err != nil {
		fail(exitUsage, "%v", err)
	}
	memoryBytes, err := types.ParseMemory(*memory)
	if err != nil {
		fail(exitUsage, "%v", err)
	}
	if err := requireResourceSupport(c, client, cpuMillis, memoryBytes); err != nil {
		die("%v", err)
	}

	declared := serviceSecrets(workloadSecrets, globalSecrets)
	if err := setSecretEnvs(declared, secretEnvs, false); err != nil {
		fail(exitUsage, "%v", err)
	}
	if err := requireEnvSecretSupport(c, client, secretEnvs); err != nil {
		die("%v", err)
	}

	resp, err := client.SubmitContainer(c, &gen.SubmitContainerRequest{
		Spec: &gen.ContainerSpec{
			Name:          *name,
			Image:         image,
			Command:       command,
			Env:           []string(envs),
			Ports:         portMappings,
			Volumes:       parseVolumes(volumes),
			Labels:        parseLabels(labels),
			SecretRefs:    parseSecretRefs(secrets),
			ConfigRefs:    parseConfigRefs(configs),
			Replicas:      int32(*replicas),
			RestartPolicy: *restart,
			Relocatable:   *relocatable,
			CpuMillis:     cpuMillis,
			MemoryBytes:   memoryBytes,
			Secrets:       declared,
			SecretOwners:  secretOwners(*secretOwner),
		},
	})
	if err != nil {
		die("submit container: %v", err)
	}
	finishSubmit(c, client, resp, *wait)
}

func runStackCmd(server string, args []string) {
	fs := flag.NewFlagSet("stack", flag.ExitOnError)
	name := fs.String("name", "", "stack name (required)")
	file := fs.String("f", "", "path to compose file (required)")
	replicas := fs.Int("replicas", 1, "number of stack instances to run across nodes")
	relocatable := fs.Bool("relocatable", false, "allow moving to another node when its node is lost, even with volumes")
	update := fs.Bool("update", false, "replace the definition of the existing stack of that name in place, keeping its node, secrets and volumes")
	wait, timeout := waitFlags(fs)
	var secrets, secretMounts, configs, workloadSecrets, globalSecrets, owners stringList
	fs.Var(&workloadSecrets, "workload-secret", "mount a service's own secret at /run/secrets/NAME, as `SERVICE:NAME` (repeatable); set it with \"ctl secret set\"")
	fs.Var(&globalSecrets, "global-secret", "mount a global secret into a service, as `SERVICE:[FILE=]NAME` (repeatable)")
	var secretEnvs stringList
	fs.Var(&secretEnvs, "secret-env", "also set a variable from a service's declared secret file, as `SERVICE:VAR=FILE` (repeatable)")
	fs.Var(&owners, "secret-owner", "make a service's secret files readable only by one user, as `SERVICE=UID[:GID]` (repeatable)")
	fs.Var(&secrets, "secret", "inject secret as env var `ENV_VAR=secret_name` (repeatable)")
	fs.Var(&secretMounts, "secret-mount", "mount secret as a file `SERVICE:secret_name[:target[:mode]]` (repeatable)")
	fs.Var(&configs, "config", "inject config value as env var `ENV_VAR=config_name` (repeatable)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ctl stack --name NAME -f FILE [--update] [--secret ENV_VAR=secret_name] [--secret-mount SERVICE:secret_name[:target[:mode]]] [--config ENV_VAR=config_name]")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)

	if *name == "" || *file == "" {
		fmt.Fprintln(os.Stderr, "error: --name and -f are required")
		fs.Usage()
		os.Exit(exitUsage)
	}
	if *replicas < 1 {
		die("--replicas must be at least 1")
	}

	data, err := os.ReadFile(*file)
	if err != nil {
		die("read %s: %v", *file, err)
	}

	declared, err := stackSecrets(workloadSecrets, globalSecrets)
	if err != nil {
		die("%v", err)
	}
	if err := setSecretEnvs(declared, secretEnvs, true); err != nil {
		fail(exitUsage, "%v", err)
	}
	secretOwnersByService, err := stackSecretOwners(owners)
	if err != nil {
		die("%v", err)
	}

	conn, client := dial(server)
	defer conn.Close()
	c, cancel := submitCtx(*wait, *timeout)
	defer cancel()

	if err := requireEnvSecretSupport(c, client, secretEnvs); err != nil {
		die("%v", err)
	}

	resp, err := client.SubmitStack(c, &gen.SubmitStackRequest{
		Update: *update,
		Spec: &gen.ComposeStackSpec{
			Name:         *name,
			Replicas:     int32(*replicas),
			ComposeYaml:  string(data),
			SecretRefs:   parseSecretRefs(secrets),
			SecretMounts: parseSecretMounts(secretMounts),
			ConfigRefs:   parseConfigRefs(configs),
			Relocatable:  *relocatable,
			Secrets:      declared,
			SecretOwners: secretOwnersByService,
		},
	})
	if err != nil {
		die("submit stack: %v", err)
	}
	finishSubmit(c, client, resp, *wait)
}

// requireResourceSupport refuses to send limits to a cluster with an older
// node: an older leader would drop the fields and run without them.
func requireResourceSupport(ctx context.Context, client gen.ControlServiceClient, cpuMillis uint32, memoryBytes uint64) error {
	if cpuMillis == 0 && memoryBytes == 0 {
		return nil
	}
	resp, err := client.ListNodes(ctx, &gen.ListNodesRequest{})
	if err != nil {
		return err
	}
	for _, n := range resp.Nodes {
		if n.ProtocolVersion < raft.ResourcesProtocol {
			return fmt.Errorf("CPU and memory limits need every node upgraded first; node %s is older", n.NodeId)
		}
	}
	return nil
}

// setSecretEnvs applies --secret-env to the declared secrets: VAR=FILE, or
// SERVICE:VAR=FILE for a stack.
func setSecretEnvs(secrets []*gen.ServiceSecret, entries []string, stack bool) error {
	for _, entry := range entries {
		service, assignment, form := "", entry, "VAR=FILE"
		if stack {
			service, assignment, _ = strings.Cut(entry, ":")
			form = "SERVICE:VAR=FILE"
		}
		variable, file, ok := strings.Cut(assignment, "=")
		if !ok || variable == "" || file == "" || stack && service == "" {
			return fmt.Errorf("invalid --secret-env %q: expected %s", entry, form)
		}
		i := slices.IndexFunc(secrets, func(s *gen.ServiceSecret) bool { return s.Service == service && s.Name == file })
		if i < 0 {
			return fmt.Errorf("--secret-env %q: declare %s with --workload-secret or --global-secret", entry, file)
		}
		if secrets[i].Env != "" {
			return fmt.Errorf("--secret-env: %s is given two variables", file)
		}
		secrets[i].Env = variable
	}
	return nil
}

// requireEnvSecretSupport refuses to send a variable to a cluster with an
// older node: it would start the container without it.
func requireEnvSecretSupport(ctx context.Context, client gen.ControlServiceClient, entries []string) error {
	if len(entries) == 0 {
		return nil
	}
	resp, err := client.ListNodes(ctx, &gen.ListNodesRequest{})
	if err != nil {
		return err
	}
	for _, n := range resp.Nodes {
		if n.ProtocolVersion < raft.EnvSecretsProtocol {
			return fmt.Errorf("secrets as environment variables need every node upgraded first; node %s is older", n.NodeId)
		}
	}
	return nil
}

// ── Parsers ───────────────────────────────────────────────────────────────────

func parsePorts(ports []string) ([]*gen.PortMapping, error) {
	out := make([]*gen.PortMapping, 0, len(ports))
	for _, raw := range ports {
		proto := "tcp"
		p := raw
		if i := strings.LastIndex(p, "/"); i >= 0 {
			proto = p[i+1:]
			p = p[:i]
		}
		// Accept both CONTAINER and HOST:CONTAINER (host port is ignored by the
		// orchestrator — it auto-assigns one from the port pool).
		halves := strings.SplitN(p, ":", 2)
		var ctrStr string
		if len(halves) == 2 {
			ctrStr = halves[1]
		} else {
			ctrStr = halves[0]
		}
		ctr, err := strconv.ParseUint(ctrStr, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("bad container port in %q: %v", raw, err)
		}
		out = append(out, &gen.PortMapping{
			ContainerPort: uint32(ctr),
			Protocol:      proto,
		})
	}
	return out, nil
}

// parseVolumes accepts bind mounts (SOURCE:TARGET[:ro]) and, with a "secret:"
// prefix, file-mounted secrets: secret:SECRET_NAME[:TARGET[:MODE]]. TARGET
// defaults to /run/secrets/SECRET_NAME when omitted; MODE (octal) defaults to 0400.
func parseVolumes(volumes []string) []*gen.VolumeMount {
	out := make([]*gen.VolumeMount, 0, len(volumes))
	for _, raw := range volumes {
		if rest, ok := strings.CutPrefix(raw, "secret:"); ok {
			parts := strings.SplitN(rest, ":", 3)
			if len(parts) == 0 || parts[0] == "" {
				die("invalid volume %q — want secret:SECRET_NAME[:TARGET[:MODE]]", raw)
			}
			vm := &gen.VolumeMount{Type: "secret", Source: parts[0]}
			if len(parts) > 1 {
				vm.Target = parts[1]
			}
			if len(parts) > 2 {
				mode, err := strconv.ParseUint(parts[2], 8, 32)
				if err != nil {
					die("invalid mode in volume %q: %v", raw, err)
				}
				vm.Mode = uint32(mode)
			}
			out = append(out, vm)
			continue
		}
		v, ro := raw, false
		if strings.HasSuffix(v, ":ro") {
			ro = true
			v = v[:len(v)-3]
		}
		halves := strings.SplitN(v, ":", 2)
		if len(halves) != 2 {
			die("invalid volume %q — want SOURCE:TARGET[:ro]", raw)
		}
		out = append(out, &gen.VolumeMount{Source: halves[0], Target: halves[1], ReadOnly: ro})
	}
	return out
}

// parseSecretMounts converts "SERVICE:secret_name[:target[:mode]]" entries
// (for `ctl stack --secret-mount`) into ComposeSecretMount protos.
func parseSecretMounts(mounts []string) []*gen.ComposeSecretMount {
	out := make([]*gen.ComposeSecretMount, 0, len(mounts))
	for _, raw := range mounts {
		parts := strings.SplitN(raw, ":", 4)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			die("invalid --secret-mount %q — want SERVICE:secret_name[:target[:mode]]", raw)
		}
		m := &gen.ComposeSecretMount{Service: parts[0], SecretName: parts[1]}
		if len(parts) > 2 {
			m.Target = parts[2]
		}
		if len(parts) > 3 {
			mode, err := strconv.ParseUint(parts[3], 8, 32)
			if err != nil {
				die("invalid mode in --secret-mount %q: %v", raw, err)
			}
			m.Mode = uint32(mode)
		}
		out = append(out, m)
	}
	return out
}

func parseLabels(labels []string) map[string]string {
	m := make(map[string]string, len(labels))
	for _, kv := range labels {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// parseSecretRefs converts "ENV_VAR=secret_name" entries into a map.
func parseSecretRefs(refs []string) map[string]string {
	if len(refs) == 0 {
		return nil
	}
	m := make(map[string]string, len(refs))
	for _, kv := range refs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		} else {
			die("invalid --secret %q: expected ENV_VAR=secret_name", kv)
		}
	}
	return m
}

// parseConfigRefs converts "ENV_VAR=config_name" entries into a map.
func parseConfigRefs(refs []string) map[string]string {
	if len(refs) == 0 {
		return nil
	}
	m := make(map[string]string, len(refs))
	for _, kv := range refs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		} else {
			die("invalid --config %q: expected ENV_VAR=config_name", kv)
		}
	}
	return m
}

// serviceSecrets builds a container's declarations from --workload-secret and
// --global-secret.
func serviceSecrets(workload, global []string) []*gen.ServiceSecret {
	var out []*gen.ServiceSecret
	for _, name := range workload {
		out = append(out, &gen.ServiceSecret{Name: name})
	}
	for _, name := range global {
		out = append(out, globalSecret("", name))
	}
	return out
}

func secretOwners(owner string) map[string]string {
	if owner == "" {
		return nil
	}
	return map[string]string{"": owner}
}

// globalSecret declares a global secret from [FILE=]NAME, where FILE is the
// file name the service sees.
func globalSecret(service, entry string) *gen.ServiceSecret {
	s := &gen.ServiceSecret{Service: service, Name: entry, Scope: "global"}
	if file, name, ok := strings.Cut(entry, "="); ok && file != name {
		s.Name, s.Global = file, name
	}
	return s
}

// stackSecrets builds a stack's declarations from SERVICE:NAME entries.
func stackSecrets(workload, global []string) ([]*gen.ServiceSecret, error) {
	var out []*gen.ServiceSecret
	for scope, entries := range [][]string{workload, global} {
		for _, entry := range entries {
			service, name, ok := strings.Cut(entry, ":")
			if !ok || service == "" || name == "" {
				return nil, fmt.Errorf("invalid secret %q: expected SERVICE:NAME", entry)
			}
			s := &gen.ServiceSecret{Service: service, Name: name}
			if scope == 1 {
				s = globalSecret(service, name)
			}
			out = append(out, s)
		}
	}
	return out, nil
}

func stackSecretOwners(entries []string) (map[string]string, error) {
	var out map[string]string
	for _, entry := range entries {
		service, owner, ok := strings.Cut(entry, "=")
		if !ok || service == "" || owner == "" {
			return nil, fmt.Errorf("invalid --secret-owner %q: expected SERVICE=UID[:GID]", entry)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[service] = owner
	}
	return out, nil
}
