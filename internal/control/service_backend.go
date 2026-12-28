package control

import (
	"fmt"
	"strings"

	internraft "github.com/eghansah/orchestrator/internal/raft"
)

// BackendProblem says why nothing can be proxied to containerPort of the
// workload fqdn names ("workload" or "service.workload"), or returns "".
// Without a host port allocated for it, proxyd leaves the entry out and
// clients get "connection refused".
func BackendProblem(state internraft.ClusterState, fqdn string, containerPort uint32) string {
	name := fqdn[strings.LastIndex(fqdn, ".")+1:]
	for _, wl := range state.Workloads {
		if wl.Name() != name || wl.GroupName != "" {
			continue
		}
		for _, pa := range wl.PortAllocations {
			if pa.ContainerPort == containerPort && pa.AllocatedPort != 0 {
				return ""
			}
		}
		return fmt.Sprintf("no host port allocated for container port %d on workload %q: "+
			"add a ports entry (e.g. ports: [\"%d\"]) to the workload definition and redeploy",
			containerPort, name, containerPort)
	}
	return fmt.Sprintf("workload %q not found: deploy the workload before creating a service", name)
}
