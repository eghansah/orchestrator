package control

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/tlsutil"
	"github.com/eghansah/orchestrator/pkg/types"
)

func TestHeadlessServiceLifecycleAndCollisions(t *testing.T) {
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "leader")
	if err != nil {
		t.Fatal(err)
	}
	ctrl := New(peer, "leader", "", cert, nil, t.TempDir(), "")
	if err := peer.ApplyWorkload(types.Workload{ID: "pay", Kind: types.KindContainer, Container: &types.ContainerSpec{Name: "payments", Replicas: 3}}); err != nil {
		t.Fatal(err)
	}
	target := types.HeadlessTarget{WorkloadID: "pay", Selection: types.HeadlessReplica, ReplicaIndex: 2}

	created, err := ctrl.ApplyHeadlessService(types.HeadlessService{Name: "payments-pinned", ContainerPort: 8080, Target: target})
	if err != nil || created.ID == "" || created.CreatedAt.IsZero() {
		t.Fatalf("create: %+v %v", created, err)
	}
	if _, err := ctrl.ApplyHeadlessService(types.HeadlessService{Name: "PAYMENTS-PINNED", ContainerPort: 1, Target: target}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate alias: %v", err)
	}
	if _, err := ctrl.ApplyHeadlessService(types.HeadlessService{Name: "payments-0", ContainerPort: 1, Target: target}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("alias over a replica name: %v", err)
	}

	// Repointing keeps identity.
	repointed := created
	repointed.Target = types.HeadlessTarget{WorkloadID: "pay", Selection: types.HeadlessGroup}
	updated, err := ctrl.ApplyHeadlessService(repointed)
	if err != nil || updated.ID != created.ID || !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("update: %+v %v", updated, err)
	}
	if got := peer.State().HeadlessServices[created.ID].Target.Selection; got != types.HeadlessGroup {
		t.Fatalf("target not repointed: %s", got)
	}

	// The workload submission path rejects a name the alias holds.
	resp, err := ctrl.SubmitContainer(context.Background(), &gen.SubmitContainerRequest{Spec: &gen.ContainerSpec{Name: "payments-pinned", Image: "alpine"}})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("workload over an alias: resp=%v err=%v", resp, err)
	}

	if err := ctrl.RemoveHeadlessService(created.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := peer.State().Workloads["pay"]; !ok || len(peer.State().HeadlessServices) != 0 {
		t.Fatal("delete removed the workload or kept the alias")
	}
	if err := ctrl.RemoveHeadlessService(created.ID); status.Code(err) != codes.NotFound {
		t.Fatalf("second delete: %v", err)
	}
}

func TestMigrateHeadlessTargetsToNameBinding(t *testing.T) {
	peer, err := internraft.NewInmemPeer("leader")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Shutdown() })
	cert, err := tlsutil.LoadOrCreate(t.TempDir(), "leader")
	if err != nil {
		t.Fatal(err)
	}
	ctrl := New(peer, "leader", "", cert, nil, t.TempDir(), "")
	if err := peer.ApplyWorkload(types.Workload{ID: "shop", Kind: types.KindStack, Stack: &types.ComposeStackSpec{Name: "shop"}}); err != nil {
		t.Fatal(err)
	}
	// Aliases as saved before name binding: one live, one whose workload is gone.
	for _, hs := range []types.HeadlessService{
		{ID: "a", Name: "shop-api", ContainerPort: 80, Target: types.HeadlessTarget{WorkloadID: "shop", Selection: types.HeadlessGroup, ComposeService: "api"}},
		{ID: "b", Name: "orphan", ContainerPort: 80, Target: types.HeadlessTarget{WorkloadID: "gone", Selection: types.HeadlessGroup}},
	} {
		if err := peer.ApplyHeadlessService(hs); err != nil {
			t.Fatal(err)
		}
	}
	ctrl.MigrateHeadlessTargets()
	index := peer.AppliedIndex()
	ctrl.MigrateHeadlessTargets() // idempotent: nothing left to write
	if peer.AppliedIndex() != index {
		t.Fatal("second migration wrote to Raft")
	}
	got := peer.State().HeadlessServices
	if a := got["a"].Target; a.WorkloadKind != types.KindStack || a.WorkloadName != "shop" || a.WorkloadID != "" || a.ComposeService != "api" {
		t.Fatalf("migrated target %+v", a)
	}
	if b := got["b"].Target; b.WorkloadID != "gone" || b.WorkloadName != "" {
		t.Fatalf("orphan target changed: %+v", b)
	}
}
