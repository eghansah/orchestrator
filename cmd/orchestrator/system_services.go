package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/eghansah/orchestrator/internal/meshcidr"
	"github.com/eghansah/orchestrator/internal/nerdctl"
	internraft "github.com/eghansah/orchestrator/internal/raft"
	"github.com/eghansah/orchestrator/internal/systemservices"
)

func inspectSystemContainer(ctx context.Context, cfg config, name string) (string, bool, error) {
	out, err := nerdctlCmd(ctx, cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, "inspect", "--type=container", "--format", "{{.State.Status}}", name).Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			out = append(out, exitError.Stderr...)
		}
		err = fmt.Errorf("inspect %s: %w: %s", name, err, strings.TrimSpace(string(out)))
		if nerdctl.IsContainerNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	state := strings.TrimSpace(string(out))
	if state == "" {
		return "", false, fmt.Errorf("empty container status for %s", name)
	}
	return state, true, nil
}

func systemCommand(ctx context.Context, cfg config, args ...string) ([]byte, error) {
	out, err := nerdctlCmd(ctx, cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("nerdctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func systemRuntime(cfg config) (*nerdctl.Client, error) {
	return nerdctl.NewClient(cfg.nerdctlBin, cfg.namespace, cfg.containerdAddr, cfg.dataDir, "", 0)
}

func startSystemContainer(ctx context.Context, cfg config, name string, args ...string) ([]byte, error) {
	out, err := systemCommand(ctx, cfg, args...)
	if err == nil {
		return out, nil
	}
	runtime, runtimeErr := systemRuntime(cfg)
	if runtimeErr != nil {
		return out, err
	}
	repaired, repairErr := runtime.RecoverNameConflict(ctx, name, string(out))
	if repairErr != nil {
		return out, fmt.Errorf("%w; name-store recovery: %v", err, repairErr)
	}
	if !repaired {
		return out, err
	}
	return systemCommand(ctx, cfg, args...)
}

// Explicit Stop removes the system container so its restart supervisor cannot
// revive it. Bind-mounted application configuration and certificates remain.
func stopSystemContainer(ctx context.Context, cfg config, name string) error {
	state, exists, err := inspectSystemContainer(ctx, cfg, name)
	if err != nil {
		return err
	}
	if exists {
		if state == "running" || state == "paused" {
			if _, err := systemCommand(ctx, cfg, "stop", name); err != nil {
				return err
			}
		}
		// A container with --restart always may move from exited to restarting
		// between inspect and removal. Force removal also stops that restart
		// monitor, so the next reconciliation can create a clean replacement.
		if _, err := systemCommand(ctx, cfg, "rm", "-f", name); err != nil {
			return err
		}
	}
	runtime, err := systemRuntime(cfg)
	if err != nil {
		return err
	}
	if _, err := runtime.RecoverStaleName(ctx, name); err != nil {
		return err
	}
	if name == "meshrouterd" {
		if previous, ok := readMeshrouterdState(cfg.dataDir); ok && previous.RlkPortID != 0 {
			if err := rlkDeletePort(xdgRuntimeDir(), previous.RlkPortID); err != nil {
				return err
			}
			previous.RlkPortID = 0
			return writeMeshrouterdState(cfg.dataDir, previous)
		}
	}
	return nil
}

func registerIngressService(services *systemservices.Controller, nc *nerdctl.Client, cfg config) {
	services.Register("ingressd", func(ctx context.Context) error {
		native, err := nc.NetworkNative(ctx, meshNetworkName)
		return reconcileIngressd(ctx, cfg, err == nil && native.Internal)
	}, func(ctx context.Context) error { return stopSystemContainer(ctx, cfg, "ingressd") })
}

func registerMeshService(services *systemservices.Controller, peer *internraft.Peer, nc *nerdctl.Client, cfg config) {
	services.Register("meshrouterd", func(ctx context.Context) error {
		state := peer.State()
		node, ok := state.Nodes[cfg.nodeID]
		if !ok || node.MeshAddr == "" || node.MeshSubnet == "" {
			return fmt.Errorf("mesh subnet is not assigned yet")
		}
		native, err := nc.NetworkNative(ctx, meshNetworkName)
		if err != nil {
			return fmt.Errorf("mesh network is not ready: %w", err)
		}
		if !native.Internal {
			return fmt.Errorf("mesh network is awaiting migration")
		}
		cidr := state.MeshCIDR
		if cidr == "" {
			cidr = meshcidr.Legacy
		}
		return reconcileMeshRouter(ctx, cfg, node.MeshAddr, node.MeshSubnet, cidr, native.BridgeDevice)
	}, func(ctx context.Context) error { return stopSystemContainer(ctx, cfg, "meshrouterd") })
}

const systemServicePoll = 5 * time.Second
