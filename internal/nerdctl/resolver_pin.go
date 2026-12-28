package nerdctl

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
)

// Rootless nerdctl always writes rootlesskit's own resolver (10.0.2.1 with
// gvisor-tap-vsock) as the FIRST nameserver of every container, ahead of any
// --dns or compose `dns:` setting, and it ignores a bind mount over
// /etc/resolv.conf. Go and glibc resolvers treat an NXDOMAIN from the first
// nameserver as final, so on a host whose upstream answers NXDOMAIN for
// svc.local a container's `db.svc.local` fails with "no such host" even though
// the mesh gateway, listed second, would have answered it. (musl asks every
// nameserver at once, which hides the problem.)
//
// nerdctl keeps each container's generated resolv.conf on the host and
// bind-mounts that file, so rewriting it in place takes effect inside the
// running container at once and survives restarts. The agent does this for
// managed containers so the svc.local resolver comes first.

// ResolvConf is the part of a resolv.conf that decides how svc.local resolves.
type ResolvConf struct {
	Nameservers []string `json:"nameservers"`
	Search      []string `json:"search,omitempty"`
}

// ParseResolvConf reads the nameserver and search lines of a resolv.conf.
func ParseResolvConf(content string) ResolvConf {
	var rc ResolvConf
	for _, line := range strings.Split(content, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			rc.Nameservers = append(rc.Nameservers, f[1])
		case "search":
			rc.Search = append(rc.Search, f[1:]...)
		}
	}
	return rc
}

// pinNameserver returns content with `nameserver ip` as its first nameserver,
// keeping every other line (the other nameservers stay as fallbacks), and
// whether anything changed.
func pinNameserver(content, ip string) (string, bool) {
	if strings.TrimSpace(content) == "" {
		return "nameserver " + ip + "\n", true
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	first := -1
	for i, l := range lines {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "nameserver" {
			first = i
			if f[1] == ip {
				return content, false
			}
			break
		}
	}
	var out []string
	for i, l := range lines {
		if i == first {
			out = append(out, "nameserver "+ip)
		}
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "nameserver" && f[1] == ip {
			continue // moved to the front
		}
		out = append(out, l)
	}
	if first < 0 {
		out = append(out, "nameserver "+ip)
	}
	return strings.Join(out, "\n") + "\n", true
}

// pinResolvConfFile makes ip the first nameserver of the resolv.conf at path,
// in place: the container sees the file through a bind mount of this inode.
// Reports whether it changed the file.
func pinResolvConfFile(path, ip string) (bool, error) {
	return rewriteResolvConf(path, ip, pinNameserver)
}

func rewriteResolvConf(path, ip string, edit func(content, ip string) (string, bool)) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	updated, changed := edit(string(data), ip)
	if !changed {
		return false, nil
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	// Truncate-and-write keeps the inode. The empty-file window is microseconds
	// and resolvers re-read the file only when it changes.
	return true, os.WriteFile(path, []byte(updated), mode)
}

// ResolverExpectation returns the address that must be a managed container's
// first nameserver, and the port the resolver listens on. ip is empty when the
// node injects no DNS; a port other than 53 cannot be put in a resolv.conf.
func (c *Client) ResolverExpectation() (ip string, port uint32) {
	_, ip, port, err := c.containerNetwork()
	if err != nil {
		return "", 0
	}
	return ip, port
}

// pinnable returns the nameserver to pin, or "" when none can be: DNS is off,
// or it listens on a port that resolv.conf cannot express.
func (c *Client) pinnable() string {
	ip, port := c.ResolverExpectation()
	if ip == "" || port != 53 {
		return ""
	}
	return ip
}

// soleNameserver returns content with `nameserver ip` as its only nameserver,
// and whether anything changed.
func soleNameserver(content, ip string) (string, bool) {
	rc := ParseResolvConf(content)
	if len(rc.Nameservers) == 1 && rc.Nameservers[0] == ip {
		return content, false
	}
	var out []string
	for _, l := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
		if f := strings.Fields(l); l != "" && (len(f) == 0 || f[0] != "nameserver") {
			out = append(out, l)
		}
	}
	return strings.Join(append(out, "nameserver "+ip), "\n") + "\n", true
}

// pinProtected makes the proxy the only resolver of a protected application.
// nerdctl puts the rootless resolver ahead of --dns, and a second resolver
// would answer with addresses that go around the proxy's virtual IPs.
func pinProtected(name string, r ContainerInspectResult) {
	app, err := netip.ParseAddr(r.Config.Labels[MTLSLabel])
	if err != nil || r.ResolvConfPath == "" || !r.State.Running {
		return
	}
	proxy := app.Next().String() // PrivateNetwork.ProxyIP follows AppIP
	changed, err := rewriteResolvConf(r.ResolvConfPath, proxy, soleNameserver)
	if err != nil {
		slog.Warn("nerdctl: cannot set container resolver", "container", name, "path", r.ResolvConfPath, "err", err)
	} else if changed {
		slog.Info("nerdctl: proxy set as the only resolver", "container", name, "nameserver", proxy)
	}
}

// pinResolvers fixes the resolv.conf of every managed container in inspected.
// Containers the orchestrator did not place (such as the ingress and mesh
// system containers) are left alone: meshrouterd is the resolver itself.
func (c *Client) pinResolvers(inspected map[string]ContainerInspectResult) {
	for name, r := range inspected {
		pinProtected(name, r)
	}
	ip := c.pinnable()
	if ip == "" {
		return
	}
	for name, r := range inspected {
		if r.Config.Labels[workloadIDLabel] == "" || r.Config.Labels[MTLSLabel] != "" || r.ResolvConfPath == "" || !r.State.Running {
			continue
		}
		changed, err := pinResolvConfFile(r.ResolvConfPath, ip)
		if err != nil {
			slog.Warn("nerdctl: cannot set container resolver", "container", name, "path", r.ResolvConfPath, "err", err)
			continue
		}
		if changed {
			slog.Info("nerdctl: svc.local resolver set as first nameserver", "container", name, "nameserver", ip)
		}
	}
}

// pinContainers inspects the named containers and fixes their resolvers. A
// failure is logged, not returned: the periodic pass repairs it.
func (c *Client) pinContainers(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	inspected, err := c.inspectContainers(ctx, names)
	if err != nil {
		slog.Warn("nerdctl: cannot inspect containers to set their resolver", "err", err)
		return
	}
	c.pinResolvers(inspected)
}

// stackContainerNames lists the containers of a compose project.
func (c *Client) stackContainerNames(ctx context.Context, project string) []string {
	out, err := c.runStdout(ctx, "ps", "-a", "--format", "{{.Names}}", "--filter", "label=com.docker.compose.project="+project)
	if err != nil {
		slog.Warn("nerdctl: cannot list stack containers to set their resolver", "stack", project, "err", err)
		return nil
	}
	return strings.Fields(string(out))
}

// inspectContainers is nerdctl inspect for the named containers, keyed by name.
func (c *Client) inspectContainers(ctx context.Context, names []string) (map[string]ContainerInspectResult, error) {
	out, err := c.runStdout(ctx, append([]string{"inspect", "--type=container", "--"}, names...)...)
	if err != nil {
		return nil, err
	}
	var results []ContainerInspectResult
	if err := json.Unmarshal(out, &results); err != nil {
		return nil, fmt.Errorf("decode container inspect: %w", err)
	}
	m := make(map[string]ContainerInspectResult, len(results))
	for _, r := range results {
		m[strings.TrimPrefix(r.Name, "/")] = r
	}
	return m, nil
}

// ContainerResolver is one managed container's effective resolver setup.
type ContainerResolver struct {
	Container string `json:"container"`
	ResolvConf
}

// ContainerResolvers reports the resolv.conf of each running managed
// container, read from the file the container mounts.
func (c *Client) ContainerResolvers(ctx context.Context) ([]ContainerResolver, error) {
	all, err := c.ListContainers(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ac := range all {
		if ac.WorkloadID != "" && ac.State == "running" && ac.MTLS == nil {
			names = append(names, ac.Name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	inspected, err := c.inspectContainers(ctx, names)
	if err != nil {
		return nil, err
	}
	var out []ContainerResolver
	for _, name := range names {
		r, ok := inspected[name]
		if !ok || r.ResolvConfPath == "" {
			continue
		}
		data, err := os.ReadFile(r.ResolvConfPath)
		if err != nil {
			continue
		}
		out = append(out, ContainerResolver{Container: name, ResolvConf: ParseResolvConf(string(data))})
	}
	return out, nil
}
