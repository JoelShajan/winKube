package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
	"github.com/JoelShajan/winKube/internal/network"
	"github.com/JoelShajan/winKube/internal/projection"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func (d *dockerRuntime) filter() string {
	filter, _ := json.Marshal(map[string][]string{"label": {ownerKey + "=" + d.owner}})
	return url.QueryEscape(string(filter))
}

// ListContainers rebuilds ownership from lab labels. Members that share
// a network namespace report the namespace holder's address.
func (d *dockerRuntime) ListContainers(ctx context.Context, r *cri.ListContainersRequest) (*cri.ListContainersResponse, error) {
	d.pauseGate.Lock()
	defer d.pauseGate.Unlock()
	d.pauseMu.Lock()
	defer d.pauseMu.Unlock()
	var rows []struct {
		Names                     []string
		Mounts                    []struct{ Type, Name string }
		ID, Image, ImageID, State string
		NetworkSettings           struct {
			Networks map[string]struct{ IPAddress string }
		}
		Created int64
		Labels  map[string]string
	}
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+d.filter(), nil, &rows); err != nil {
		return nil, err
	}
	addresses := map[string]string{}
	pauses := map[string]string{}
	fixed := map[string]string{}
	for _, row := range rows {
		uid := row.Labels[pauseKey]
		if uid == "" || row.Labels[podKey] != "" || row.Labels[ownerKey] != d.owner || !safeID.MatchString(uid) || len(row.ID) != 64 || len(row.Names) == 0 || row.Names[0] != "/"+d.pauseName(uid) {
			continue
		}
		if d.bridge != nil && row.ImageID != d.bridge.image {
			return nil, errors.New("unexpected sandbox image")
		}
		if row.State != "running" && d.bridge != nil {
			if err := d.call(ctx, "POST", "/containers/"+row.ID+"/start", nil, nil); err != nil {
				return nil, err
			}
		}
		if ip := row.Labels[fixedAddressKey]; ip != "" {
			actual := row.NetworkSettings.Networks[d.netName()].IPAddress
			if fixed[ip] != "" || (actual != "" && actual != ip) {
				return nil, errors.New("inconsistent sandbox address reservation")
			}
			fixed[ip] = row.ID
		}
		pauses[uid] = row.ID
		addresses[uid] = row.NetworkSettings.Networks[d.netName()].IPAddress
		if row.Labels[contract.NodeNetwork] == "true" && d.bridge != nil {
			addresses[uid] = d.bridge.nodes[row.Labels[contract.Node]].ip
		}
		d.mu.Lock()
		if d.sandboxes[uid] == nil {
			d.sandboxes[uid] = &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: uid}, Labels: map[string]string{contract.Node: row.Labels[contract.Node]}}
		}
		d.mu.Unlock()
	}
	d.pauses = pauses
	d.fixedHolders = fixed
	res := &cri.ListContainersResponse{}
	for _, c := range rows {
		uid := c.Labels[podKey]
		if uid == "" || c.Labels[ownerKey] != d.owner || len(c.ID) != 64 {
			continue
		}
		n, err := strconv.ParseUint(c.Labels[restartKey], 10, 32)
		if err != nil {
			continue
		}
		state := cri.ContainerState_CONTAINER_EXITED
		switch c.State {
		case "running", "paused", "restarting":
			state = cri.ContainerState_CONTAINER_RUNNING
		case "created":
			state = cri.ContainerState_CONTAINER_CREATED
		}
		d.mu.Lock()
		d.owned[c.ID] = uid
		for _, mount := range c.Mounts {
			if mount.Type == "volume" {
				d.trackProjection(c.ID, mountKey{uid, c.Labels["io.kubernetes.container.name"], mount.Name})
			}
		}
		if name := c.Labels[messageVolume]; name != "" {
			d.messages[c.ID] = name
		}
		if d.sandboxes[uid] == nil {
			d.sandboxes[uid] = &cri.PodSandboxConfig{Metadata: &cri.PodSandboxMetadata{Uid: uid}, Labels: map[string]string{contract.Node: c.Labels[contract.Node]}}
		}
		d.mu.Unlock()
		if f := r.Filter; f != nil && (f.Id != "" && f.Id != c.ID || f.PodSandboxId != "" && f.PodSandboxId != uid || f.State != nil && f.State.State != state) {
			continue
		}
		ip := c.NetworkSettings.Networks[d.netName()].IPAddress
		if addr, ok := addresses[uid]; ok {
			ip = addr
		}
		res.Containers = append(res.Containers, &cri.Container{Id: c.ID, PodSandboxId: uid, Annotations: map[string]string{network.PodAddress: ip}, Metadata: &cri.ContainerMetadata{Name: c.Labels["io.kubernetes.container.name"], Attempt: uint32(n)}, Labels: map[string]string{contract.PodUID: uid, contract.Cluster: d.owner, contract.Node: c.Labels[contract.Node]}, Image: &cri.ImageSpec{Image: c.Image}, ImageRef: c.ImageID, CreatedAt: c.Created * 1e9, State: state})
	}
	return res, nil
}

func exposedPorts(config *cri.PodSandboxConfig, image imageInfo) (map[string]any, error) {
	ports := map[string]any{}
	add := func(port int) {
		key := strconv.Itoa(port) + "/tcp"
		ports[key] = struct{}{}
	}
	for _, p := range config.PortMappings {
		if p == nil || p.ContainerPort < 1 || p.ContainerPort > 65535 {
			return nil, errors.New("invalid container port")
		}
		if p.HostPort != 0 {
			loop, err := netip.ParseAddr(config.Annotations[contract.NodeLoopback])
			if err != nil || !loop.Is4() || !loop.IsLoopback() || p.HostPort < 1 || p.HostPort > 65535 || (p.Protocol != cri.Protocol_TCP && p.Protocol != cri.Protocol_UDP) {
				return nil, errors.New("invalid local port mapping")
			}
			continue
		}
		if p.Protocol != cri.Protocol_TCP {
			return nil, errors.New("invalid TCP mapping")
		}
		add(int(p.ContainerPort))
	}
	if len(ports) == 0 {
		for k := range image.Config.ExposedPorts {
			if v, ok := strings.CutSuffix(k, "/tcp"); ok {
				n, err := strconv.Atoi(v)
				if err == nil && n > 0 && n <= 65535 {
					add(n)
				}
			}
		}
	}
	if len(ports) > 64 {
		return nil, errors.New("too many exposed ports")
	}
	return ports, nil
}

// CreateContainer translates one sandbox member into an owned Docker object.
// The worker starts it separately after successful creation.
func (d *dockerRuntime) CreateContainer(ctx context.Context, r *cri.CreateContainerRequest) (*cri.CreateContainerResponse, error) {
	cfg := r.Config
	uid := r.PodSandboxId
	// Register rollback before taking the lease so it runs after unlock.
	// The engine may otherwise recreate a removed source at attach time.
	var message string
	defer func() {
		if message != "" {
			d.discardMessage(uid, message)
		}
	}()
	d.volumeGate.RLock()
	defer d.volumeGate.RUnlock()
	d.mu.Lock()
	known := d.sandboxes[uid] != nil
	sandbox := r.SandboxConfig
	d.mu.Unlock()
	if !known || sandbox.GetMetadata().GetUid() != uid || cfg == nil || cfg.Image == nil || !safeID.MatchString(cfg.GetMetadata().GetName()) {
		return nil, errors.New("invalid container or sandbox")
	}
	if err := contract.CheckLinuxSecurity(cfg); err != nil {
		return nil, err
	}
	if sandbox.GetLinux().GetSecurityContext().GetSelinuxOptions() != nil || cfg.Linux.SecurityContext.SelinuxOptions != nil {
		return nil, status.Error(codes.FailedPrecondition, "Docker adapter cannot enforce SELinux labels")
	}
	for _, m := range cfg.Mounts {
		if m.GetSelinuxRelabel() {
			return nil, status.Error(codes.FailedPrecondition, "Docker adapter cannot relabel SELinux volumes")
		}
	}
	if cfg.Linux.SecurityContext.Seccomp != nil && !d.builtinSeccomp(ctx) {
		return nil, status.Error(codes.FailedPrecondition, "Docker built-in seccomp unavailable")
	}
	im, err := d.inspectImage(ctx, cfg.Image.Image)
	if err != nil {
		return nil, err
	}
	if im.Os != "linux" || im.Architecture != "amd64" {
		return nil, errors.New("requires linux/amd64 image")
	}
	ports, err := exposedPorts(sandbox, im)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{ownerKey: d.owner, podKey: uid, contract.Node: cfg.Labels[contract.Node], restartKey: fmt.Sprint(cfg.Metadata.Attempt), "io.kubernetes.container.name": cfg.Metadata.Name}
	host := map[string]any{"CapDrop": []string{"NET_RAW", "NET_ADMIN"}, "SecurityOpt": []string{"no-new-privileges"},
		"LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": fmt.Sprintf("%dm", d.options.LogMiB), "max-file": strconv.Itoa(d.options.LogFiles)}}}
	// An omitted field preserves the engine policy. Never send an explicit
	// unlimited value that could override the operator's default.
	if d.options.PIDLimit > 0 {
		host["PidsLimit"] = d.options.PIDLimit
	}
	body := map[string]any{"Image": im.ID, "Labels": labels, "ExposedPorts": ports, "WorkingDir": cfg.WorkingDir, "Hostname": sandbox.Hostname, "Domainname": sandbox.Annotations[contract.PodDomain]}
	if cfg.Tty || cfg.Stdin {
		body["Tty"], body["OpenStdin"], body["StdinOnce"] = cfg.Tty, cfg.Stdin, cfg.StdinOnce
	}
	if len(cfg.Command) > 0 {
		body["Entrypoint"] = cfg.Command
		body["Cmd"] = []string{}
	}
	if len(cfg.Args) > 0 {
		body["Cmd"] = cfg.Args
	}
	var env []string
	for _, v := range cfg.Envs {
		env = append(env, v.Key+"="+string(v.Value))
	}
	body["Env"] = env
	if res := cfg.GetLinux().GetResources(); res != nil {
		host["Memory"] = res.MemoryLimitInBytes
		host["CpuPeriod"] = res.CpuPeriod
		host["CpuQuota"] = res.CpuQuota
		host["CpuShares"] = res.CpuShares
	}
	if sc := cfg.GetLinux().GetSecurityContext(); sc != nil {
		host["ReadonlyRootfs"] = sc.ReadonlyRootfs
		var groups []string
		for _, group := range sc.SupplementalGroups {
			if !contract.ValidLinuxID(&group) {
				return nil, errors.New("invalid supplemental group")
			}
			groups = append(groups, fmt.Sprint(group))
		}
		if len(groups) > 0 {
			host["GroupAdd"] = groups
		}
		if sc.Privileged {
			return nil, errors.New("privileged mode unsupported")
		}
		if sc.RunAsUser != nil {
			user := fmt.Sprint(sc.RunAsUser.Value)
			if sc.RunAsGroup != nil {
				user += ":" + fmt.Sprint(sc.RunAsGroup.Value)
			}
			body["User"] = user
		} else if cfg.Annotations["winkube.local/non-root"] == "true" {
			user, err := strconv.ParseUint(strings.Split(im.Config.User, ":")[0], 10, 31)
			if err != nil || user == 0 {
				return nil, errors.New("cannot verify non-root image user")
			}
		}
		if sc.Capabilities != nil {
			host["CapDrop"] = append([]string{"NET_RAW", "NET_ADMIN"}, sc.Capabilities.DropCapabilities...)
		}
	}
	var mounts []any
	hasImage := false
	for _, m := range cfg.Mounts {
		if m.Image != nil {
			if !d.imageVolumes.Load() || !m.Readonly || m.HostPath != "" || m.Image.Image == "" || (m.ImageSubPath != "" && !projection.ValidPath(m.ImageSubPath)) {
				return nil, errors.New("invalid image volume")
			}
			image, err := d.inspectImage(ctx, m.Image.Image)
			if err != nil || image.ID != m.Image.Image || image.Os != "linux" || image.Architecture != "amd64" {
				return nil, errors.New("invalid volume image identity")
			}
			mount := map[string]any{"Type": "image", "Source": image.ID, "Target": m.ContainerPath, "ReadOnly": true}
			if m.ImageSubPath != "" {
				mount["ImageOptions"] = map[string]string{"Subpath": m.ImageSubPath}
			}
			mounts = append(mounts, mount)
			hasImage = true
			continue
		}
		nodeStorageMount := strings.HasPrefix(m.HostPath, "winkube-node-")
		if !nodeStorageMount && !d.allowedMount(uid, cfg.Metadata.Name, m.HostPath, m.Readonly) {
			return nil, errors.New("only owned volumes are allowed")
		}
		if claim, ok := strings.CutPrefix(m.HostPath, "winkube-pvc-"+d.owner+"-"); ok {
			if _, err := d.persistent(ctx, claim, false); err != nil {
				return nil, err
			}
		}
		mount := volumeMount(m.HostPath, m.ContainerPath, m.Readonly)
		d.mu.Lock()
		rel := d.subPaths[mountKey{uid, cfg.Metadata.Name, m.HostPath}][m.ContainerPath]
		d.mu.Unlock()
		if nodeStorageMount {
			rel, err = d.nodeGrant(mountKey{uid, cfg.Metadata.Name, m.HostPath}, m.ContainerPath, m.Readonly)
			if err != nil {
				return nil, err
			}
			node := cfg.Labels[contract.Node]
			if !safeID.MatchString(node) || node != sandbox.Labels[contract.Node] || m.HostPath != d.nodeVolume(node) {
				return nil, errors.New("invalid node mount")
			}
			labels := d.nodeLabels(node)
			if err := d.volume(ctx, m.HostPath, labels, false); err != nil {
				return nil, err
			}
			mount["VolumeOptions"].(map[string]any)["Labels"] = labels
		}
		if rel != "" {
			mount["VolumeOptions"].(map[string]any)["Subpath"] = rel
		}
		mounts = append(mounts, mount)
	}
	if dest := cfg.Annotations[contract.TerminationPath]; dest != "" {
		name, mount, err := d.messageMount(ctx, uid, dest)
		message = name
		if err != nil {
			return nil, err
		}
		labels[messageVolume] = name
		mounts = append(mounts, mount)
	}
	host["Mounts"] = mounts
	unlock := d.guards.lockStart()
	defer unlock()
	if d.bridge == nil {
		return nil, errors.New("Pod network not initialized")
	} else if sandbox.Annotations[contract.SharedSandbox] == "true" || d.guards.desired[uid].Isolated() || d.pauseID(uid) != "" {
		if err := d.ensurePause(ctx, uid, sandbox, true); err != nil {
			return nil, err
		}
		id := d.pauseID(uid)
		if id == "" {
			return nil, errors.New("shared sandbox missing")
		}
		if err := d.ensureFilter(ctx, uid, id); err != nil {
			return nil, status.Error(codes.FailedPrecondition, "network policy could not be installed")
		}
		host["NetworkMode"] = "container:" + id
		host["IpcMode"] = "container:" + id
		if sandbox.Annotations[contract.NodeNetwork] == "true" {
			node, ok := d.bridge.nodes[cfg.Labels[contract.Node]]
			if !ok || node.id == "" || sandbox.Labels[contract.Node] != cfg.Labels[contract.Node] {
				return nil, errors.New("missing logical node network")
			}
			host["NetworkMode"] = "container:" + node.id
		}
		delete(body, "Hostname")
		delete(body, "Domainname")
		delete(body, "ExposedPorts")
	} else {
		d.networkSettings(sandbox, host)
	}
	body["HostConfig"] = host
	var created struct{ ID string }
	path := "/containers/create?name=" + url.QueryEscape("winkube-"+d.owner+"-"+uid+"-"+cfg.Metadata.Name)
	if hasImage {
		// POST /containers/create first supports type=image in Engine API
		// v1.48. Keep the existing API on hosts without image volumes.
		rc, e := d.sendVersion(ctx, "v1.48", "POST", path, body, nil)
		if e != nil {
			return nil, e
		}
		defer rc.Close()
		err = json.NewDecoder(rc).Decode(&created)
	} else {
		err = d.call(ctx, "POST", path, body, &created)
	}
	if err != nil {
		return nil, err
	}
	if len(created.ID) != 64 {
		return nil, errors.New("missing container ID")
	}
	d.mu.Lock()
	d.owned[created.ID] = uid
	for _, mount := range cfg.Mounts {
		d.trackProjection(created.ID, mountKey{uid, cfg.Metadata.Name, mount.HostPath})
	}
	if message != "" {
		d.messages[created.ID] = message
		message = ""
	}
	d.mu.Unlock()
	return &cri.CreateContainerResponse{ContainerId: created.ID}, nil
}

// StartContainer installs required filters before an owned attempt can send traffic.
func (d *dockerRuntime) StartContainer(ctx context.Context, r *cri.StartContainerRequest) (*cri.StartContainerResponse, error) {
	if err := d.authorize(r.ContainerId); err != nil {
		return nil, err
	}
	if err := d.startOwned(ctx, r.ContainerId); err != nil {
		return nil, err
	}
	d.releaseStagingHolders(ctx, r.ContainerId)
	return &cri.StartContainerResponse{}, nil
}

func (d *dockerRuntime) startOwned(ctx context.Context, id string) error {
	unlock := d.guards.lockStart()
	defer unlock()
	d.mu.Lock()
	uid := d.owned[id]
	d.mu.Unlock()
	if d.guards.desired[uid].Isolated() {
		id := d.pauseID(uid)
		if id == "" {
			return status.Error(codes.FailedPrecondition, "network policy changed during creation")
		}
		if err := d.ensureFilter(ctx, uid, id); err != nil {
			return status.Error(codes.FailedPrecondition, "network policy could not be installed")
		}
	}
	return d.call(ctx, "POST", "/containers/"+id+"/start", nil, nil)
}

// StopContainer requests termination with the supplied grace period in seconds.
func (d *dockerRuntime) StopContainer(ctx context.Context, r *cri.StopContainerRequest) (*cri.StopContainerResponse, error) {
	if err := d.authorize(r.ContainerId); err != nil {
		return nil, err
	}
	err := d.call(ctx, "POST", fmt.Sprintf("/containers/%s/stop?t=%d", r.ContainerId, r.Timeout), nil, nil)
	if errors.Is(err, errMissing) {
		err = nil
	}
	return &cri.StopContainerResponse{}, err
}

// RemoveContainer releases an owned attempt and its cached policy state.
// An object already removed by the engine requires no further engine call.
func (d *dockerRuntime) RemoveContainer(ctx context.Context, r *cri.RemoveContainerRequest) (*cri.RemoveContainerResponse, error) {
	if err := d.authorize(r.ContainerId); err != nil {
		return nil, err
	}
	err := d.call(ctx, "DELETE", "/containers/"+r.ContainerId+"?force=1&v=1", nil, nil)
	if err != nil && !errors.Is(err, errMissing) {
		return nil, err
	}
	d.mu.Lock()
	uid, message := d.owned[r.ContainerId], d.messages[r.ContainerId]
	projections := d.projections[r.ContainerId]
	delete(d.projections, r.ContainerId)
	delete(d.messages, r.ContainerId)
	delete(d.owned, r.ContainerId)
	for key := range d.execs {
		if key.container == r.ContainerId {
			delete(d.execs, key)
		}
	}
	d.mu.Unlock()
	d.discardMessage(uid, message)
	d.discardProjections(projections)
	d.guards.Lock()
	delete(d.guards.installed, r.ContainerId)
	d.guards.Unlock()
	return &cri.RemoveContainerResponse{}, nil
}

type inspection struct {
	Config     struct{ Labels map[string]string }
	HostConfig struct {
		CpuPeriod, CpuQuota, CpuShares, Memory, MemorySwap int64
		NetworkMode                                        string
	}
	Image string
	State struct {
		Status                string
		Running, OOMKilled    bool
		ExitCode              int32
		StartedAt, FinishedAt time.Time
	}
	NetworkSettings struct {
		Ports    map[string][]struct{ HostIP, HostPort string }
		Networks map[string]struct{ IPAddress string }
	}
}

func (d *dockerRuntime) inspect(ctx context.Context, id string) (inspection, error) {
	var i inspection
	if err := d.authorize(id); err != nil {
		return i, err
	}
	err := d.call(ctx, "GET", "/containers/"+id+"/json", nil, &i)
	return i, err
}

// ContainerStatus maps inspection data to CRI timestamps and exit reasons.
func (d *dockerRuntime) ContainerStatus(ctx context.Context, r *cri.ContainerStatusRequest) (*cri.ContainerStatusResponse, error) {
	i, err := d.inspect(ctx, r.ContainerId)
	if err != nil {
		return nil, err
	}
	s := &cri.ContainerStatus{Id: r.ContainerId, ImageRef: i.Image, Resources: &cri.ContainerResources{Linux: i.resources()}, StartedAt: i.State.StartedAt.UnixNano(), ExitCode: i.State.ExitCode}
	if i.State.Running {
		s.State = cri.ContainerState_CONTAINER_RUNNING
	} else {
		s.State = cri.ContainerState_CONTAINER_EXITED
		s.FinishedAt = i.State.FinishedAt.UnixNano()
		switch {
		case i.State.OOMKilled:
			s.Reason = "OOMKilled"
		case s.ExitCode != 0:
			s.Reason = "Error"
		default:
			s.Reason = "Completed"
		}
	}
	return &cri.ContainerStatusResponse{Status: s}, nil
}
