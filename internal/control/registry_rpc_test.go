package control

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
)

func TestRegistryRPCsWithoutOpenBao(t *testing.T) {
	c := newCluster(t)
	ctx := context.Background()
	created, err := c.ctrl.CreateRegistry(ctx, &gen.CreateRegistryRequest{Name: "ghcr", Url: "https://ghcr.io/", Username: "me", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if created.Registry.PasswordIn != "cluster" || created.Registry.Url != "https://ghcr.io" {
		t.Errorf("created = %v", created.Registry)
	}
	stored := c.peer.State().Registries[created.Registry.Id]
	if stored.Password != "pw" || stored.PasswordPath != "" {
		t.Errorf("stored = %+v", stored)
	}
	// The list never carries a password.
	list, _ := c.ctrl.ListRegistries(ctx, &gen.ListRegistriesRequest{})
	if len(list.Registries) != 1 || list.Registries[0].Name != "ghcr" {
		t.Errorf("list = %v", list)
	}
	// A duplicate name is refused.
	if _, err := c.ctrl.CreateRegistry(ctx, &gen.CreateRegistryRequest{Name: "ghcr", Url: "https://other.example"}); err == nil {
		t.Error("duplicate name accepted")
	}
}

func TestRegistryRPCsRefuseBadInput(t *testing.T) {
	c := newCluster(t)
	ctx := context.Background()
	for name, req := range map[string]*gen.CreateRegistryRequest{
		"no name":           {Url: "https://x.example"},
		"not a url":         {Name: "a", Url: "ghcr.io"},
		"ftp":               {Name: "a", Url: "ftp://x.example"},
		"user without pass": {Name: "a", Url: "https://x.example", Username: "u"},
		"pass without user": {Name: "a", Url: "https://x.example", Password: "p"},
	} {
		if _, err := c.ctrl.CreateRegistry(ctx, req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if _, err := c.ctrl.UpdateRegistry(ctx, &gen.UpdateRegistryRequest{Registry: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("update unknown: %v", err)
	}
	if _, err := c.ctrl.DeleteRegistry(ctx, &gen.DeleteRegistryRequest{Registry: "nope"}); status.Code(err) != codes.NotFound {
		t.Errorf("delete unknown: %v", err)
	}
}

func TestRegistryRPCsKeepThePasswordInOpenBao(t *testing.T) {
	c := newCluster(t)
	bao := c.useKVOpenBao()
	ctx := context.Background()
	created, err := c.ctrl.CreateRegistry(ctx, &gen.CreateRegistryRequest{Name: "ghcr", Url: "https://ghcr.io", Username: "me", Password: "pw1"})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Registry.Id
	stored := c.peer.State().Registries[id]
	if created.Registry.PasswordIn != "openbao" || stored.Password != "" || stored.PasswordPath == "" {
		t.Fatalf("the password must be only in OpenBao: %+v", stored)
	}
	if bao.kv["orchestrator/registry/"+id] != "pw1" {
		t.Fatalf("bao = %v", bao.kv)
	}

	// An update by name that changes only the password keeps the rest.
	if _, err := c.ctrl.UpdateRegistry(ctx, &gen.UpdateRegistryRequest{Registry: "ghcr", Password: "pw2"}); err != nil {
		t.Fatal(err)
	}
	got := c.peer.State().Registries[id]
	if got.Username != "me" || got.URL != "https://ghcr.io" || bao.kv["orchestrator/registry/"+id] != "pw2" {
		t.Errorf("after update: %+v, bao %v", got, bao.kv)
	}
	// An update with no password leaves the stored one alone.
	if _, err := c.ctrl.UpdateRegistry(ctx, &gen.UpdateRegistryRequest{Registry: id, Username: "you"}); err != nil {
		t.Fatal(err)
	}
	if got := c.peer.State().Registries[id]; got.Username != "you" || got.PasswordPath == "" || bao.kv["orchestrator/registry/"+id] != "pw2" {
		t.Errorf("a username-only update disturbed the password: %+v", got)
	}

	if _, err := c.ctrl.DeleteRegistry(ctx, &gen.DeleteRegistryRequest{Registry: "ghcr"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := bao.kv["orchestrator/registry/"+id]; ok || len(c.peer.State().Registries) != 0 {
		t.Errorf("registry or its password remains: %v", bao.kv)
	}
}

// OpenBao configured but down: the password must not land in the cluster state.
func TestRegistryRPCDoesNotFallBackWhenOpenBaoIsDown(t *testing.T) {
	c := newCluster(t)
	bao := c.useKVOpenBao()
	bao.down = true
	_, err := c.ctrl.CreateRegistry(context.Background(), &gen.CreateRegistryRequest{Name: "ghcr", Url: "https://ghcr.io", Username: "me", Password: "pw"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
	if len(c.peer.State().Registries) != 0 {
		t.Error("a registry was stored although its password was not")
	}
}
