package control

import (
	"github.com/eghansah/orchestrator/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// checkSubmittedPorts refuses a stack whose ports cannot be given
// cluster-assigned loopback bindings, before anything is persisted or placed.
func checkSubmittedPorts(wl types.Workload) error {
	if wl.Kind != types.KindStack || wl.Stack == nil {
		return nil
	}
	if err := types.ValidateComposePorts(wl.Stack.ComposeYAML); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}
