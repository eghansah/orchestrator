package agent

import (
	"reflect"
	"testing"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestNeedsRecreation(t *testing.T) {
	got := needsRecreation([]types.ActualContainer{
		{Name: "shop-api-1", Status: "Up", ComposeProject: "shop"},                                        // pre-label compose service
		{Name: "shop-db-1", Status: "Up", ComposeProject: "shop", WorkloadID: "wl", MeshIP: "100.64.1.3"}, // current
		{Name: "web", Status: "Up 2m", WorkloadID: "wl-web"},                                              // started before mesh attach
		{Name: "old", Status: "Exited (0)", WorkloadID: "wl-old"},                                         // not running
		{Name: "manual", Status: "Up"},                                                                    // unmanaged
	})
	want := []string{"shop-api-1 (compose project shop: no workload identity label)", "web (no mesh address)"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
