package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/eghansah/orchestrator/pkg/types"
)

// maxForwardBody is gRPC's default message limit, which bounds what ForwardHTTP
// can carry in either direction.
const maxForwardBody = 4 << 20

// forwardClient relays redirects to the original caller. Following them here
// would let a container send this node's requests wherever it likes.
var forwardClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// forwardablePort reports whether port was allocated to a workload on nodeID.
// Forwarding reaches loopback, so any other port would expose whatever else
// listens only locally on this host.
func forwardablePort(workloads map[string]types.Workload, nodeID string, port uint32) bool {
	for _, wl := range workloads {
		if wl.NodeID != nodeID {
			continue
		}
		for _, pa := range wl.PortAllocations {
			if pa.AllocatedPort == port {
				return true
			}
		}
	}
	return false
}

func (ns *nodeServer) checkForwardPort(port uint32) error {
	if !forwardablePort(ns.peer.State().Workloads, ns.nodeID, port) {
		return status.Errorf(codes.PermissionDenied, "port %d is not allocated to a workload on this node", port)
	}
	return nil
}

// forwardRequest builds a request to the loopback port. path is a request URI;
// it is parsed on its own so that it can never change the target host.
func forwardRequest(ctx context.Context, method string, port uint32, path string) (*http.Request, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("path %q must start with /", path)
	}
	u, err := url.ParseRequestURI(path)
	if err != nil {
		return nil, fmt.Errorf("parse path: %w", err)
	}
	u.Scheme, u.Host = "http", fmt.Sprintf("127.0.0.1:%d", port)
	return http.NewRequestWithContext(ctx, method, u.String(), nil)
}
