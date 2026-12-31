// Command cripipe exposes two test-only CRI v1 services on private pipes.
// It is built only by test-cri.ps1 and is never part of the distribution.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/docker"
	"github.com/JoelShajan/winKube/internal/network"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type server struct {
	cri.UnimplementedRuntimeServiceServer
	cri.UnimplementedImageServiceServer
	backend    *contract.Provider
	owner, dir string
	ctx        context.Context
	paths      sync.Map
	copies     sync.Map // container ID to *logCopy
	writers    sync.WaitGroup
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
func run() (err error) {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	name := filepath.Base(root)
	if !regexp.MustCompile("^cri-test-[a-f0-9]{32}$").MatchString(name) {
		return errors.New("missing test directory")
	}
	state := filepath.Join(root, "winKubeProfiles", "lab-cri")
	ca, err := os.ReadFile(filepath.Join(state, "pki", "runtime-owner.pem"))
	if os.IsNotExist(err) {
		ca, err = os.ReadFile(filepath.Join(state, "pki", "ca.crt"))
	}
	if err != nil {
		return err
	}
	owner := fmt.Sprintf("%x", sha256.Sum256(ca))[:24]
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	p, err := docker.New(ctx, owner, docker.Options{LogMiB: 4, LogFiles: 5, LocalSlots: 110})
	if err != nil {
		return err
	}
	defer p.Close()
	n := p.Network.Plane
	cidr, err := os.ReadFile(filepath.Join(state, "pki", "service-cidr"))
	if err != nil {
		return err
	}
	defer func() {
		end, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		err = errors.Join(err, n.CloseNetwork(end))
	}()
	if _, err = n.OpenNetwork(ctx, strings.TrimSpace(string(cidr))); err != nil {
		return err
	}
	s := &server{backend: p.Provider, owner: owner, dir: filepath.Join(state, "cri-logs"), ctx: ctx}
	defer func() { cancel(); s.writers.Wait() }()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	for _, suffix := range []string{"", "-images"} {
		listener, err := winio.ListenPipe(`\\.\pipe\`+name+suffix, &winio.PipeConfig{SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")"})
		if err != nil {
			return err
		}
		server := grpc.NewServer()
		if suffix == "" {
			cri.RegisterRuntimeServiceServer(server, s)
		} else {
			cri.RegisterImageServiceServer(server, s)
		}
		defer server.Stop()
		go func() { _ = server.Serve(listener) }()
	}
	if err = os.WriteFile("ready", nil, 0600); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if _, err = os.Stat("stop"); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return ctx.Err()
}

// Version identifies the test server independently of its backing engine.
func (s *server) Version(context.Context, *cri.VersionRequest) (*cri.VersionResponse, error) {
	return &cri.VersionResponse{Version: "0.1.0", RuntimeName: "pipe-lab", RuntimeVersion: "1.0", RuntimeApiVersion: "v1"}, nil
}

// Status advertises the handler checked on every sandbox request.
func (s *server) Status(ctx context.Context, r *cri.StatusRequest) (*cri.StatusResponse, error) {
	out, err := s.backend.Runtime.Status(ctx, r)
	if err == nil {
		out.RuntimeHandlers = []*cri.RuntimeHandler{{Name: "lab"}}
	}
	return out, err
}

// RunPodSandbox checks the selected handler, lab identity and log directory.
func (s *server) RunPodSandbox(ctx context.Context, r *cri.RunPodSandboxRequest) (*cri.RunPodSandboxResponse, error) {
	cfg := r.Config
	if r.RuntimeHandler != "lab" || cfg.GetLabels()[contract.Cluster] != s.owner || len(cfg.PortMappings) != 0 || !strings.EqualFold(cfg.LogDirectory, s.dir) {
		return nil, errors.New("unexpected sandbox settings")
	}
	return s.backend.Runtime.RunPodSandbox(ctx, r)
}

// PodSandboxStatus exposes the sandbox address through the standard CRI field.
func (s *server) PodSandboxStatus(ctx context.Context, r *cri.PodSandboxStatusRequest) (*cri.PodSandboxStatusResponse, error) {
	if holder, err := s.backend.Runtime.PodSandboxStatus(ctx, r); err == nil {
		return holder, nil
	}
	uid := r.PodSandboxId
	items, err := s.backend.Runtime.ListContainers(ctx, &cri.ListContainersRequest{Filter: &cri.ContainerFilter{PodSandboxId: uid}})
	if err != nil {
		return nil, err
	}
	var ip string
	for _, item := range items.Containers {
		if item.Annotations[network.PodAddress] != "" {
			ip = item.Annotations[network.PodAddress]
		}
	}
	return &cri.PodSandboxStatusResponse{Status: &cri.PodSandboxStatus{Id: uid, Metadata: &cri.PodSandboxMetadata{Uid: uid}, Labels: map[string]string{contract.PodUID: uid, contract.Cluster: s.owner}, State: cri.PodSandboxState_SANDBOX_READY, Network: &cri.PodSandboxNetworkStatus{Ip: ip}}}, nil
}

// ListContainers strips Docker annotations so the client must query sandbox status.
func (s *server) ListContainers(ctx context.Context, r *cri.ListContainersRequest) (*cri.ListContainersResponse, error) {
	out, err := s.backend.Runtime.ListContainers(ctx, r)
	if err != nil {
		return nil, err
	}
	for _, item := range out.Containers {
		item.Annotations = nil
	}
	return out, nil
}

// CreateContainer validates the image handler and stores the assigned log path.
func (s *server) CreateContainer(ctx context.Context, r *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	cfg := r.Config
	sc := cfg.GetLinux().GetSecurityContext()
	if cfg.GetLabels()[contract.Cluster] != s.owner || cfg.Image.GetRuntimeHandler() != "lab" || !strings.Contains(cfg.Image.Image, "/") || !sc.GetNoNewPrivs() || sc.GetSeccomp() == nil || len(cfg.Mounts) > 0 || !regexp.MustCompile(`^[0-9a-f]{32}-[0-9]+\.log$`).MatchString(cfg.LogPath) {
		return nil, errors.New("unexpected member settings")
	}
	out, err := s.backend.Runtime.CreateContainer(ctx, r)
	if err == nil {
		s.paths.Store(out.ContainerId, filepath.Join(s.dir, cfg.LogPath))
	}
	return out, err
}

type logCopy struct {
	done chan struct{}
	err  error
}

// StartContainer copies engine output to a CRI file until the stream ends.
func (s *server) StartContainer(ctx context.Context, r *cri.StartContainerRequest) (*cri.StartContainerResponse, error) {
	path, ok := s.paths.LoadAndDelete(r.ContainerId)
	if !ok {
		return nil, errors.New("missing log target")
	}
	f, err := os.Create(path.(string))
	if err != nil {
		return nil, err
	}
	out, err := s.backend.Runtime.StartContainer(ctx, r)
	if err != nil {
		f.Close()
		return nil, err
	}
	copyState := &logCopy{done: make(chan struct{})}
	s.copies.Store(r.ContainerId, copyState)
	s.writers.Go(func() {
		defer close(copyState.done)
		streamErr := s.backend.Logs(s.ctx, r.ContainerId, contract.LogOptions{Tail: -1, Follow: true}, func(rec contract.LogRecord) error {
			data := string(rec.Data)
			flag := "F"
			if !strings.HasSuffix(data, "\n") {
				flag = "P"
				data += "\n"
			}
			_, err := fmt.Fprintf(f, "%s %s %s %s", rec.Time.UTC().Format(time.RFC3339Nano), rec.Stream, flag, data)
			return err
		})
		copyState.err = errors.Join(streamErr, f.Close())
		if copyState.err != nil && s.ctx.Err() == nil {
			log.Printf("fixture log copy failed for %s: %v", r.ContainerId, copyState.err)
		}
	})
	return out, nil
}

// ListPodSandbox forwards discovery to the lab-scoped runtime.
func (s *server) ListPodSandbox(ctx context.Context, r *cri.ListPodSandboxRequest) (*cri.ListPodSandboxResponse, error) {
	return s.backend.Runtime.ListPodSandbox(ctx, r)
}

// StopPodSandbox forwards the requested sandbox ID without translation.
func (s *server) StopPodSandbox(ctx context.Context, r *cri.StopPodSandboxRequest) (*cri.StopPodSandboxResponse, error) {
	return s.backend.Runtime.StopPodSandbox(ctx, r)
}

// RemovePodSandbox lets the backing runtime release shared resources.
func (s *server) RemovePodSandbox(ctx context.Context, r *cri.RemovePodSandboxRequest) (*cri.RemovePodSandboxResponse, error) {
	return s.backend.Runtime.RemovePodSandbox(ctx, r)
}

// StopContainer preserves the worker's termination timeout.
func (s *server) StopContainer(ctx context.Context, r *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
	return s.backend.Runtime.StopContainer(ctx, r)
}

// RemoveContainer forwards removal to the owning runtime.
func (s *server) RemoveContainer(ctx context.Context, r *cri.RemoveContainerRequest) (*cri.RemoveContainerResponse, error) {
	// The worker may unlink the assigned file as soon as this RPC returns.
	// Windows requires us to close the log writer first.
	if val, ok := s.copies.Load(r.ContainerId); ok {
		writer := val.(*logCopy)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-writer.done:
			s.copies.Delete(r.ContainerId)
			if writer.err != nil {
				return nil, writer.err
			}
		}
	}
	s.paths.Delete(r.ContainerId)
	return s.backend.Runtime.RemoveContainer(ctx, r)
}

// ContainerStatus returns the backing engine's exit information.
func (s *server) ContainerStatus(ctx context.Context, r *cri.ContainerStatusRequest) (*cri.ContainerStatusResponse, error) {
	return s.backend.Runtime.ContainerStatus(ctx, r)
}

// UpdateContainerResources exercises the real CRI update path through the fixture.
func (s *server) UpdateContainerResources(ctx context.Context, r *cri.UpdateContainerResourcesRequest) (*cri.UpdateContainerResourcesResponse, error) {
	return s.backend.Runtime.UpdateContainerResources(ctx, r)
}

// ExecSync forwards probe and non-interactive exec requests.
func (s *server) ExecSync(ctx context.Context, r *cri.ExecSyncRequest) (*cri.ExecSyncResponse, error) {
	return s.backend.Runtime.ExecSync(ctx, r)
}

// ContainerStats returns NotFound for unknown IDs, including capability probes.
func (s *server) ContainerStats(ctx context.Context, r *cri.ContainerStatsRequest) (*cri.ContainerStatsResponse, error) {
	items, err := s.backend.Runtime.ListContainers(ctx, &cri.ListContainersRequest{Filter: &cri.ContainerFilter{Id: r.ContainerId}})
	if err != nil {
		return nil, err
	}
	if len(items.Containers) == 0 {
		return nil, status.Error(codes.NotFound, "missing")
	}
	return s.backend.Runtime.ContainerStats(ctx, r)
}

// PullImage accepts requests on the separate image service pipe.
func (s *server) PullImage(ctx context.Context, r *cri.PullImageRequest) (*cri.PullImageResponse, error) {
	return s.backend.Images.PullImage(ctx, r)
}

// ImageStatus checks the backing image store without pulling an image.
func (s *server) ImageStatus(ctx context.Context, r *cri.ImageStatusRequest) (*cri.ImageStatusResponse, error) {
	return s.backend.Images.ImageStatus(ctx, r)
}
