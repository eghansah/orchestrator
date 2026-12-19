package control

import (
	"context"
	"fmt"
	"log/slog"
	"time"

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
