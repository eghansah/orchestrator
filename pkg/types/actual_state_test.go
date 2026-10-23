package types

import (
	"reflect"
	"testing"
	"time"

	gen "github.com/eghansah/orchestrator/internal/grpc/gen"
	"google.golang.org/protobuf/proto"
)

func TestActualStateProtoRoundTripCarriesMeshIdentity(t *testing.T) {
	at := time.Unix(1792700000, 0)
	api := ActualContainer{WorkloadID: "wl-shop", ContainerID: "c1", Name: "shop-api-1", Status: "Up", StartedAt: at,
		MeshIP: "100.64.1.10", ComposeProject: "shop", ComposeService: "api", ComposeNumber: 1}
	in := ActualWorkloadState{NodeID: "n1", ReportedAt: at,
		Containers: []ActualContainer{api, {WorkloadID: "wl-web", ContainerID: "c2", Name: "web", Status: "Up", StartedAt: at, MeshIP: "100.64.1.2"}},
		Stacks:     []ActualStack{{WorkloadID: "wl-shop", Name: "shop", Services: []ActualContainer{api}}}}
	wire, err := proto.Marshal(ActualWorkloadStateToProto(in))
	if err != nil {
		t.Fatal(err)
	}
	var decoded gen.ActualWorkloadState
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if out := ActualWorkloadStateFromProto(&decoded); !reflect.DeepEqual(out, in) {
		t.Fatalf("round trip\n got %+v\nwant %+v", out, in)
	}
}
