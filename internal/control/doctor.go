package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/baoclient"
	"github.com/eghansah/orchestrator/internal/doctor"
	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	"github.com/eghansah/orchestrator/internal/nettroubleshoot"
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultHAProxyConfig = "/etc/haproxy/haproxy.cfg"

// doctorProbes are the outside-world operations the checks use; tests replace
// them so no check opens a real connection.
type doctorProbes struct {
	http    *http.Client
	dial    doctor.Dialer
	lookup  doctor.Resolver
	readCfg func(path string) (string, error)
}

func defaultProbes() doctorProbes {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return doctorProbes{
		http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		dial: d.DialContext,
		lookup: func(ctx context.Context, name string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, name)
		},
		readCfg: func(path string) (string, error) {
			b, err := os.ReadFile(path)
			return string(b), err
		},
	}
}

// RunDoctor runs the deployment readiness checks from this node.
func (s *Server) RunDoctor(ctx context.Context, req *gen.RunDoctorRequest) (*gen.RunDoctorResponse, error) {
	if len(req.Images) > 50 || len(req.Domains) > 50 {
		return nil, status.Error(codes.InvalidArgument, "at most 50 images and 50 domains per run")
	}
	probes := s.probes
	if probes.http == nil {
		probes = defaultProbes()
	}
	var checks []doctor.Check
	checks = append(checks, s.registryChecks(ctx, probes, req.Images)...)
	checks = append(checks, s.openBaoCheck(ctx, req.NeedsSecrets))
	checks = append(checks, s.nodeNetworkChecks(ctx)...)
	checks = append(checks, s.serviceChecks()...)
	proxy := s.proxyProtocolCheck(ctx, probes, req.HaproxyConfig)
	checks = append(checks, proxy)
	checks = append(checks, s.domainChecks(ctx, probes, req.Domains)...)

	resp := &gen.RunDoctorResponse{NodeId: s.nodeID, Ok: !doctor.Failed(checks), GeneratedAt: time.Now().Unix()}
	for _, c := range checks {
		resp.Checks = append(resp.Checks, &gen.DoctorCheck{
			Id: c.ID, Category: c.Category, Subject: c.Subject, Status: string(c.Status),
			Scope: string(c.Scope), Message: c.Message, Next: c.Next,
		})
	}
	return resp, nil
}

// registryChecks tests that each image can be pulled with the login the
// cluster would send for it.
func (s *Server) registryChecks(ctx context.Context, p doctorProbes, images []string) []doctor.Check {
	var out []doctor.Check
	seen := map[string]bool{}
	for _, img := range images {
		if seen[img] {
			continue
		}
		seen[img] = true
		ref, err := doctor.ParseImage(img)
		if err != nil {
			out = append(out, doctor.Check{ID: "registry", Category: "registry", Subject: img, Status: doctor.Fail, Scope: doctor.Cluster, Message: err.Error()})
			continue
		}
		var login *doctor.Login
		key := types.ImageRegistryKey(img)
		for _, r := range s.peer.State().Registries {
			if types.RegistryKey(r.URL) == key {
				login = &doctor.Login{Name: r.Name, URL: r.URL}
				break
			}
		}
		for _, l := range s.RegistryLogins(ctx, []string{img}) {
			if login == nil {
				login = &doctor.Login{Name: l.Host, URL: "https://" + l.Host}
			}
			login.Username, login.Password = l.Username, l.Password
			break
		}
		out = append(out, doctor.CheckPull(ctx, p.http, ref, login))
	}
	return out
}

// openBaoCheck reports whether secrets can be delivered.
func (s *Server) openBaoCheck(ctx context.Context, needed bool) doctor.Check {
	c := doctor.Check{ID: "openbao", Category: "secrets", Subject: "OpenBao", Scope: doctor.Cluster}
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		if needed {
			c.Status = doctor.Fail
			c.Message = "OpenBao is not configured, so secrets cannot be delivered"
			c.Next = []string{"configure it under Secrets in the web console, or see docs/production.md (Workload secrets)"}
		} else {
			c.Status = doctor.Skip
			c.Message = "OpenBao is not configured; it is needed only for secrets (use --secrets to require it)"
		}
		return c
	}
	bao := baoclient.New(cfg.Address, cfg.Token, cfg.Mount, types.OpenBaoTrustBundle(s.peer.State().TrustedCAs), cfg.InsecureSkipVerify)
	st, err := bao.SealStatus(ctx)
	switch {
	case err != nil:
		c.Status, c.Scope = doctor.Fail, doctor.External
		c.Message = fmt.Sprintf("OpenBao at %s is not reachable from this node: %v", cfg.Address, err)
		c.Next = []string{"check that OpenBao is running and its address and CA are right: ctl bao status"}
	case st.Sealed:
		c.Status = doctor.Fail
		c.Message = fmt.Sprintf("OpenBao is sealed (%d of %d unseal key shares submitted)", st.Progress, st.Threshold)
		c.Next = []string{"ctl bao unseal"}
	default:
		if err := s.workloadSecretsReady(); err != nil {
			c.Status = doctor.Fail
			c.Message = "OpenBao is up, but workload secrets cannot be delivered: " + err.Error()
			c.Next = []string{"see docs/production.md (Workload secrets)"}
		} else {
			c.Status = doctor.Pass
			c.Message = "OpenBao is unsealed and ready for workload secrets"
		}
	}
	return c
}

// nodeNetworkChecks turns this node's resolver and listener reports into checks.
func (s *Server) nodeNetworkChecks(ctx context.Context) []doctor.Check {
	dns := doctor.Check{ID: "dns", Category: "dns", Subject: "container DNS on " + s.nodeID, Scope: doctor.Cluster}
	if s.agent == nil {
		dns.Status, dns.Message = doctor.Skip, "this node has no agent"
		return []doctor.Check{dns}
	}
	report, err := s.agent.AnalyzeNetworks(ctx)
	if err != nil {
		dns.Status, dns.Message = doctor.Fail, "cannot read this node's networking: "+err.Error()
		dns.Next = []string{"ctl network troubleshoot"}
		return []doctor.Check{dns}
	}
	checks := []doctor.Check{dnsCheck(dns, report.Resolvers)}
	checks = append(checks, listenerCheck(s.nodeID, report.Proxy))
	stranded, err := s.agent.StrandedVolumes()
	checks = append(checks, volumeCheck(s.nodeID, stranded, err))
	return checks
}

func dnsCheck(c doctor.Check, r *nettroubleshoot.ResolverReport) doctor.Check {
	switch {
	case r == nil:
		c.Status, c.Message = doctor.Warn, "this node's container resolvers could not be read"
		c.Next = []string{"ctl network troubleshoot"}
	case r.Problem != "":
		c.Status, c.Message = doctor.Fail, r.Problem
		c.Next = []string{"ctl network troubleshoot"}
	default:
		var bad []string
		for _, ct := range r.Containers {
			if !ct.OK {
				bad = append(bad, ct.Container+": "+ct.Problem)
			}
		}
		if len(bad) > 0 {
			c.Status = doctor.Fail
			c.Message = fmt.Sprintf("%d of %d containers cannot resolve svc.local names: %s", len(bad), len(r.Containers), strings.Join(bad, "; "))
			c.Next = []string{"ctl network troubleshoot", "recreate those containers if the resolver order is wrong (the agent corrects it on its next poll)"}
		} else {
			c.Status = doctor.Pass
			c.Message = fmt.Sprintf("svc.local resolves first in all %d running managed containers", len(r.Containers))
		}
	}
	return c
}

func listenerCheck(node string, p *nettroubleshoot.ProxyListeners) doctor.Check {
	c := doctor.Check{ID: "listeners", Category: "services", Subject: "service listeners on " + node, Scope: doctor.Cluster}
	switch {
	case p == nil:
		c.Status, c.Message = doctor.Skip, "proxyd has not written a status file on this node: it is not running, or no service is placed here"
	case p.Error != "":
		c.Status, c.Message = doctor.Warn, "the proxyd status file is unreadable: "+p.Error
	case p.Stale:
		c.Status = doctor.Fail
		c.Message = "proxyd has not reported recently; it is probably not running, so no service port accepts connections"
		c.Next = []string{"ctl network troubleshoot", "restart the node's orchestrator"}
	default:
		var down []string
		for _, l := range p.Listeners {
			if !l.Ready {
				down = append(down, fmt.Sprintf("%s (%s): %s", l.Service, l.Addr, l.Error))
			}
		}
		if len(down) > 0 {
			c.Status = doctor.Fail
			c.Message = "listeners not accepting connections: " + strings.Join(down, "; ")
			c.Next = []string{"ctl network troubleshoot"}
		} else {
			c.Status, c.Message = doctor.Pass, fmt.Sprintf("%d service listeners are bound", len(p.Listeners))
		}
	}
	return c
}

// volumeCheck reports named volumes with data under another nerdctl data root.
func volumeCheck(node string, stranded []nerdctl.VolumeCopies, err error) doctor.Check {
	c := doctor.Check{ID: "volumes", Category: "storage", Subject: "named volumes on " + node, Scope: doctor.Cluster, Status: doctor.Pass,
		Message: "no volume has data outside the data root in use"}
	if err != nil {
		c.Status, c.Message = doctor.Warn, "cannot read the nerdctl data roots: "+err.Error()
		return c
	}
	var lines []string
	for _, v := range stranded {
		what := "also has data in "
		if v.Missing {
			what, c.Status = "is empty or absent here; its data is in ", doctor.Fail
		} else if c.Status != doctor.Fail {
			c.Status = doctor.Warn
		}
		lines = append(lines, v.Name+" "+what+strings.Join(v.Others, ", "))
	}
	if len(lines) > 0 {
		c.Message = strings.Join(lines, "\n")
		c.Next = []string{"see docs/production.md (nerdctl data root) before deleting or moving anything"}
	}
	return c
}

// serviceChecks verifies that each service endpoint has a running backend.
func (s *Server) serviceChecks() []doctor.Check {
	state := s.peer.State()
	actual := s.allStates()
	now := time.Now()
	var out []doctor.Check
	names := make([]string, 0, len(state.Services))
	byName := map[string]types.Service{}
	for _, svc := range state.Services {
		names = append(names, svc.Name)
		byName[svc.Name] = svc
	}
	slices.Sort(names)
	for _, name := range names {
		svc := byName[name]
		c := doctor.Check{ID: "service", Category: "services", Subject: fmt.Sprintf("%s → %s:%d", svc.Name, svc.ContainerFQDN, svc.ContainerPort), Scope: doctor.Cluster}
		target := svc.ContainerFQDN
		if i := strings.LastIndex(target, "."); i >= 0 {
			target = target[i+1:]
		}
		var wl *types.Workload
		for _, w := range state.Workloads {
			if w.Name() == target && w.GroupName == "" {
				w := w
				wl = &w
				break
			}
		}
		switch {
		case wl == nil:
			c.Status, c.Message = doctor.Fail, fmt.Sprintf("no workload named %q: the service points at nothing", target)
			c.Next = []string{"ctl ps", "ctl service rm " + svc.ID + "   # if the workload is gone for good"}
		case wl.Phase != types.PhaseRunning:
			in := s.inspectOne(*wl, nil, actual, now)
			c.Status, c.Message = doctor.Fail, fmt.Sprintf("workload %s is %s", target, strings.ToLower(in.Phase.String()))
			if in.Summary != "" {
				c.Message += ": " + in.Summary
			}
			c.Next = []string{"ctl inspect " + target, "ctl logs " + target}
		default:
			in := s.inspectOne(*wl, nil, actual, now)
			if in.Summary != "" {
				c.Status, c.Message = doctor.Fail, "workload "+target+" is running but unhealthy: "+in.Summary
				c.Next = []string{"ctl inspect " + target, "ctl logs " + target}
			} else if wl.ReplicaCount() <= 1 && !hasPort(*wl, svc.ContainerPort) {
				c.Status = doctor.Fail
				c.Message = fmt.Sprintf("workload %s does not publish container port %d", target, svc.ContainerPort)
				c.Next = []string{"ctl service rm " + svc.ID + " and create it again with a port the container publishes"}
			} else {
				c.Status, c.Message = doctor.Pass, "the backend is running and publishes the port"
			}
		}
		out = append(out, c)
	}
	return out
}

func hasPort(wl types.Workload, port uint32) bool {
	for _, pa := range wl.PortAllocations {
		if pa.ContainerPort == port {
			return true
		}
	}
	return len(wl.PortAllocations) == 0 // not allocated yet: the workload check above covers it
}

// proxyProtocolCheck probes the ingressd bind recorded by this node and reads
// the host HAProxy configuration, if it can. It returns the check.
func (s *Server) proxyProtocolCheck(ctx context.Context, p doctorProbes, cfgPath string) doctor.Check {
	skip := func(msg string) doctor.Check {
		return doctor.Check{ID: "proxy-protocol", Category: "ingress", Subject: "ingressd", Status: doctor.Skip, Scope: doctor.Cluster, Message: msg}
	}
	data, err := os.ReadFile(filepath.Join(s.dataDir, "system", "ingressd.json"))
	if err != nil {
		return skip("ingressd is not managed on this node (no ingressd state file); run this on the node that serves ingress")
	}
	var st struct {
		HTTPBind string `json:"http_bind"`
	}
	if json.Unmarshal(data, &st) != nil || st.HTTPBind == "" {
		return skip("ingressd has no HTTP bind recorded on this node")
	}
	if cfgPath == "" {
		cfgPath = defaultHAProxyConfig
	}
	hostCfg, _ := p.readCfg(cfgPath)
	bind := probeBind(st.HTTPBind)
	probe := doctor.ProbeProxyProtocol(ctx, p.dial, bind)
	return doctor.CheckProxyProtocol(bind, probe, hostCfg, cfgPath)
}

// probeBind picks the address to probe from a comma-separated bind list: a
// loopback one, which is what a proxy on this host dials, or else the first.
func probeBind(list string) string {
	addrs := strings.Split(list, ",")
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		if host, _, err := net.SplitHostPort(a); err == nil && net.ParseIP(host).IsLoopback() {
			return a
		}
	}
	return strings.TrimSpace(addrs[0])
}

// domainChecks probes HTTP-01 reachability for the requested domains, or for
// every ACME domain when none is named.
func (s *Server) domainChecks(ctx context.Context, p doctorProbes, requested []string) []doctor.Check {
	state := s.peer.State()
	known := map[string]types.Domain{}
	for _, d := range state.Domains {
		known[strings.ToLower(d.Name)] = d
	}
	names := requested
	if len(names) == 0 {
		for _, d := range known {
			if d.CertificateSource == "acme" {
				names = append(names, d.Name)
			}
		}
	}
	slices.Sort(names)
	var out []doctor.Check
	for _, name := range slices.Compact(names) {
		d := known[strings.ToLower(name)]
		probe := doctor.ProbeHTTP01(ctx, p.lookup, p.http, name)
		c := doctor.CheckDomain(name, probe, d.ACMELastError, d.ACMEFailures)
		out = append(out, c)
	}
	if len(out) == 0 {
		out = append(out, doctor.Check{ID: "acme", Category: "tls", Subject: "domains", Status: doctor.Skip, Scope: doctor.Cluster,
			Message: "no domain uses Let's Encrypt; name one with --domain to test it before creating it"})
	}
	return out
}
