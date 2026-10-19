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
