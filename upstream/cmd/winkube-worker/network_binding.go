package main

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
)

// Validate a pair before connecting to the runtime or opening a network.
// A CRI service owns sandbox attachment, including any CNI plugin calls.
func selectNetwork(engine, requested string) (string, error) {
	var compatible string
	switch engine {
	case "docker":
		compatible = "docker"
	case "cri":
		compatible = "runtime"
	default:
		return "", errors.New("unknown worker runtime")
	}
	if requested != "" && requested != compatible {
		return "", fmt.Errorf("incompatible network for %s. Use --network %s", engine, compatible)
	}
	return compatible, nil
}

// Derive cluster features from the bound network. A runtime reporting a
// Pod IP does not imply that a worker can route a Service or dial a Pod.
func effectiveFeatures(runtime contract.Features, binding network.Binding) contract.Features {
	_, nodes := binding.Plane.(network.NodeProvider)
	runtime.HostPort = runtime.HostPort && nodes && binding.Policy
	runtime.NodeNetwork = runtime.NodeNetwork && nodes && binding.Policy
	runtime.ClusterEgress = binding.Cluster != nil && binding.Plane != nil
	runtime.TCP = binding.Connections != nil
	runtime.Services = binding.Plane != nil
	runtime.DNS = binding.Plane != nil
	runtime.NetworkPolicy = binding.Plane != nil && binding.Policy
	return runtime
}

func (w *worker) features() contract.Features {
	return effectiveFeatures(w.backend.Capabilities(), w.binding)
}

func (w *worker) dialPod(ctx context.Context, id string, port int32) (net.Conn, error) {
	if w.binding.Connections == nil {
		return nil, errors.New("network provider cannot dial Pod ports")
	}
	return w.binding.Connections.Dial(ctx, id, port)
}
