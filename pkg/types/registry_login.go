package types

import (
	"net/url"
	"sort"
	"strings"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

// dockerHubHosts are the names Docker Hub goes by in registry URLs and images.
var dockerHubHosts = map[string]bool{
	"docker.io": true, "index.docker.io": true, "registry-1.docker.io": true, "registry.hub.docker.com": true,
}

// RegistryKey reduces a registry URL or a bare host to the form used to match
// it against an image: the lower-case host (with port), and "docker.io" for
// every name Docker Hub goes by.
func RegistryKey(urlOrHost string) string {
	host := strings.TrimSpace(urlOrHost)
	if u, err := url.Parse(host); err == nil && u.Host != "" {
		host = u.Host
	}
	host = strings.ToLower(strings.TrimRight(host, "/"))
	if dockerHubHosts[host] {
		return "docker.io"
	}
	return host
}

// ImageRegistryKey is the registry an image reference is pulled from. An image
// with no registry part comes from Docker Hub.
func ImageRegistryKey(image string) string {
	first, _, found := strings.Cut(image, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return RegistryKey(first)
	}
	return "docker.io"
}

// WorkloadImages lists the images a workload pulls. A compose service whose
// image is built, or set through a variable, is left out.
func WorkloadImages(w Workload) []string {
	switch {
	case w.Container != nil:
		return []string{w.Container.Image}
	case w.Stack != nil:
		services, err := ComposeServices(w.Stack.ComposeYAML)
		if err != nil {
			return nil
		}
		var out []string
		for _, svc := range services {
			if svc.Image != "" && !strings.Contains(svc.Image, "$") {
				out = append(out, svc.Image)
			}
		}
		return out
	}
	return nil
}

// LoginsForImages picks, from registries whose passwords are filled in, the
// logins needed to pull images: one per registry host actually used. Registries
// without a username, and hosts no image uses, yield nothing, so a node is never
// sent a login it has no use for.
func LoginsForImages(images []string, registries []Registry) []RegistryLogin {
	used := map[string]bool{}
	for _, img := range images {
		used[ImageRegistryKey(img)] = true
	}
	byHost := map[string]RegistryLogin{}
	for _, r := range registries {
		key := RegistryKey(r.URL)
		if r.Username == "" || !used[key] {
			continue
		}
		if _, dup := byHost[key]; dup {
			continue
		}
		byHost[key] = RegistryLogin{Host: key, Username: r.Username, Password: r.Password}
	}
	out := make([]RegistryLogin, 0, len(byHost))
	for _, l := range byHost {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

func RegistryLoginsToProto(in []RegistryLogin) []*gen.RegistryLogin {
	var out []*gen.RegistryLogin
	for _, l := range in {
		out = append(out, &gen.RegistryLogin{Host: l.Host, Username: l.Username, Password: l.Password})
	}
	return out
}

func RegistryLoginsFromProto(in []*gen.RegistryLogin) []RegistryLogin {
	var out []RegistryLogin
	for _, l := range in {
		out = append(out, RegistryLogin{Host: l.Host, Username: l.Username, Password: l.Password})
	}
	return out
}
