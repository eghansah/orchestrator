package control

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"github.com/eghansah/orchestrator/pkg/types"
)

// A registry's password is kept in OpenBao when it is configured, and only a
// path to it is stored in the cluster state. Without OpenBao it stays in the
// cluster state, as it always did, and the caller is told.

// RegistryPassword returns a registry's password, from OpenBao or the cluster
// state.
func (s *Server) RegistryPassword(ctx context.Context, r types.Registry) (string, error) {
	if r.PasswordPath == "" {
		return r.Password, nil
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return "", err
	}
	return bao.Read(ctx, r.PasswordPath)
}

// ResolvedRegistries returns every registry with its password filled in. A
// password that cannot be read is logged and left empty, so that one sealed or
// unreachable OpenBao does not stop registries that need none.
func (s *Server) ResolvedRegistries(ctx context.Context) map[string]types.Registry {
	out := map[string]types.Registry{}
	for id, r := range s.peer.State().Registries {
		if r.PasswordPath != "" {
			pw, err := s.RegistryPassword(ctx, r)
			if err != nil {
				slog.Warn("registry password unavailable", "registry", r.Name, "err", err)
			}
			r.Password = pw
		}
		out[id] = r
	}
	return out
}

// RegistryLogins picks the logins to send with a placement or a cron firing:
// only for registries the images come from, and only when they have one. Reading
// a password from OpenBao is skipped for every other registry.
func (s *Server) RegistryLogins(ctx context.Context, images []string) []types.RegistryLogin {
	if len(images) == 0 {
		return nil
	}
	var needed []types.Registry
	for _, r := range s.peer.State().Registries {
		if r.Username == "" {
			continue
		}
		if len(types.LoginsForImages(images, []types.Registry{{URL: r.URL, Username: r.Username}})) == 0 {
			continue
		}
		if r.PasswordPath != "" {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			pw, err := s.RegistryPassword(ctx, r)
			cancel()
			if err != nil {
				slog.Warn("registry password unavailable; pulling without its login", "registry", r.Name, "err", err)
				continue
			}
			r.Password = pw
		}
		needed = append(needed, r)
	}
	return types.LoginsForImages(images, needed)
}

// StoreRegistryPassword writes a registry's password to OpenBao and returns the
// path to keep in the cluster state. With OpenBao not configured it returns an
// empty path and no error: the caller keeps the password in the cluster state.
// With OpenBao configured but unreachable it is an error, so a password is never
// quietly stored somewhere weaker.
func (s *Server) StoreRegistryPassword(ctx context.Context, id, password string) (string, error) {
	cfg := s.peer.State().OpenBaoConfig
	if cfg == nil || cfg.Address == "" {
		return "", nil
	}
	bao, err := s.baoClient(ctx)
	if err != nil {
		return "", err
	}
	path := types.RegistryPasswordPrefix + id
	if err := bao.Write(ctx, path, password); err != nil {
		return "", fmt.Errorf("write the password to OpenBao: %w", err)
	}
	return path, nil
}

// DeleteRegistryPassword removes a registry's password from OpenBao, best effort.
func (s *Server) DeleteRegistryPassword(ctx context.Context, r types.Registry) {
	if r.PasswordPath == "" {
		return
	}
	if bao, err := s.baoClient(ctx); err == nil {
		_ = bao.Delete(ctx, r.PasswordPath)
	}
}

// ── Registry RPCs ─────────────────────────────────────────────────────────────

func registryToProto(r types.Registry) *gen.Registry {
	in := "none"
	switch {
	case r.PasswordPath != "":
		in = "openbao"
	case r.Password != "":
		in = "cluster"
	}
	return &gen.Registry{Id: r.ID, Name: r.Name, Url: r.URL, Username: r.Username, CreatedAt: r.CreatedAt.Unix(), PasswordIn: in}
}

func validRegistryURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url %q must be an http or https address such as https://ghcr.io", raw)
	}
	return nil
}

// findRegistry matches a registry by name or ID.
func (s *Server) findRegistry(ref string) (types.Registry, bool) {
	regs := s.peer.State().Registries
	if r, ok := regs[ref]; ok {
		return r, true
	}
	for _, r := range regs {
		if r.Name == ref {
			return r, true
		}
	}
	return types.Registry{}, false
}

// setRegistryPassword puts password where it belongs on r: in OpenBao when it is
// configured, otherwise in the cluster state. An empty password changes nothing.
func (s *Server) setRegistryPassword(ctx context.Context, r *types.Registry, password string) error {
	if password == "" {
		return nil
	}
	path, err := s.StoreRegistryPassword(ctx, r.ID, password)
	if err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if path != "" {
		r.PasswordPath, r.Password = path, ""
	} else {
		r.PasswordPath, r.Password = "", password
	}
	return nil
}

func (s *Server) ListRegistries(context.Context, *gen.ListRegistriesRequest) (*gen.ListRegistriesResponse, error) {
	resp := &gen.ListRegistriesResponse{}
	for _, r := range s.peer.State().Registries {
		resp.Registries = append(resp.Registries, registryToProto(r))
	}
	sort.Slice(resp.Registries, func(i, j int) bool { return resp.Registries[i].Name < resp.Registries[j].Name })
	return resp, nil
}

func (s *Server) CreateRegistry(ctx context.Context, req *gen.CreateRegistryRequest) (*gen.CreateRegistryResponse, error) {
	if req.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := validRegistryURL(req.Url); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if (req.Username == "") != (req.Password == "") {
		return nil, status.Error(codes.InvalidArgument, "give both a username and a password, or neither")
	}
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	reg := types.Registry{ID: newID(), Name: req.Name, URL: strings.TrimRight(req.Url, "/"), Username: req.Username, CreatedAt: time.Now().UTC()}
	if err := s.setRegistryPassword(ctx, &reg, req.Password); err != nil {
		return nil, err
	}
	if err := s.peer.ApplyRegistry(reg); err != nil {
		s.DeleteRegistryPassword(ctx, reg)
		return nil, raftStatus(err, "add registry: %v", err)
	}
	return &gen.CreateRegistryResponse{Registry: registryToProto(reg)}, nil
}

func (s *Server) UpdateRegistry(ctx context.Context, req *gen.UpdateRegistryRequest) (*gen.UpdateRegistryResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	reg, ok := s.findRegistry(req.Registry)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no registry %q", req.Registry)
	}
	if req.Url != "" {
		if err := validRegistryURL(req.Url); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		reg.URL = strings.TrimRight(req.Url, "/")
	}
	if req.Username != "" {
		reg.Username = req.Username
	}
	if err := s.setRegistryPassword(ctx, &reg, req.Password); err != nil {
		return nil, err
	}
	if err := s.peer.ApplyRegistry(reg); err != nil {
		return nil, raftStatus(err, "update registry: %v", err)
	}
	return &gen.UpdateRegistryResponse{Registry: registryToProto(reg)}, nil
}

func (s *Server) DeleteRegistry(ctx context.Context, req *gen.DeleteRegistryRequest) (*gen.DeleteRegistryResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	reg, ok := s.findRegistry(req.Registry)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no registry %q", req.Registry)
	}
	if err := s.peer.RemoveRegistry(reg.ID); err != nil {
		return nil, raftStatus(err, "remove registry: %v", err)
	}
	s.DeleteRegistryPassword(ctx, reg)
	return &gen.DeleteRegistryResponse{Accepted: true}, nil
}
