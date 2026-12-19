package tlsutil

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestControlAuthInterceptorRejectsUnconfiguredToken(t *testing.T) {
	interceptor := ControlAuthInterceptor("")
	_, err := interceptor(context.Background(), nil, &grpc.UnaryServerInfo{
		FullMethod: "/orchestrator.ControlService/ListWorkloads",
	}, func(context.Context, any) (any, error) {
		t.Fatal("handler called with unconfigured authentication")
		return nil, nil
	})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("status.Code(err) = %v, want Unauthenticated", status.Code(err))
	}
}

func TestReadOnlyTokenMayListRegistriesButNotChangeThem(t *testing.T) {
	if _, ok := readOnlyMethods["/orchestrator.ControlService/ListRegistries"]; !ok {
		t.Error("ListRegistries must be allowed to a read-only token")
	}
	for _, m := range []string{"CreateRegistry", "UpdateRegistry", "DeleteRegistry"} {
		if _, ok := readOnlyMethods["/orchestrator.ControlService/"+m]; ok {
			t.Errorf("%s must need the admin token", m)
		}
	}
}

// Container output is whatever the application printed, so reading it needs the
// admin token; an inspection holds only fields the orchestrator assembles.
func TestReadOnlyTokenMayInspectButNotReadLogs(t *testing.T) {
	if _, ok := readOnlyMethods["/orchestrator.ControlService/InspectWorkload"]; !ok {
		t.Error("InspectWorkload must be allowed to a read-only token")
	}
	if _, ok := readOnlyMethods["/orchestrator.ControlService/GetWorkloadLogs"]; ok {
		t.Error("GetWorkloadLogs must need the admin token")
	}
}
