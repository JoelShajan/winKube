package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
)

const (
	ownerKey   = "io.winkube.cluster"
	podKey     = "io.winkube.pod"
	restartKey = "io.winkube.attempt"
)

type dockerRuntime struct {
	client *http.Client
	owner  string
}

// Resolve the user's desktop context once. Only a local named pipe can serve
// ports on this Windows host. Never fall back to a network Docker endpoint.
func newDocker(ctx context.Context, owner string) (Runtime, error) {
	endpoint := os.Getenv("DOCKER_HOST")
	if endpoint == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		out, err := exec.CommandContext(ctx, "docker.exe", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
		if err != nil {
			return nil, fmt.Errorf("read Docker context: %w", err)
		}
		endpoint = strings.TrimSpace(string(out))
	}
	pipe, ok := strings.CutPrefix(endpoint, "npipe:////./pipe/")
	if !ok || pipe == "" || strings.ContainsAny(pipe, "/\\") {
		return nil, errors.New("select a local Docker named-pipe context")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return winio.DialPipeContext(ctx, "\\\\.\\pipe\\"+pipe)
		},
		ResponseHeaderTimeout: 15 * time.Second,
	}
	return &dockerRuntime{client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, owner: owner}, nil
}

var errMissing = errors.New("Docker object missing")

func (d *dockerRuntime) request(ctx context.Context, method, path string, body any) (io.ReadCloser, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker/v1.47"+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		if resp.StatusCode == 404 {
			return nil, errMissing
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("Docker %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp.Body, nil
}

func (d *dockerRuntime) call(ctx context.Context, method, path string, body, result any) error {
	rc, err := d.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer rc.Close()
	if result == nil {
		_, err = io.Copy(io.Discard, rc)
		return err
	}
	return json.NewDecoder(rc).Decode(result)
}

func (d *dockerRuntime) Check(ctx context.Context) error {
	var info struct{ Os string }
	if err := d.call(ctx, "GET", "/version", nil, &info); err != nil {
		return err
	}
	if info.Os != "linux" {
		return errors.New("switch Docker to Linux containers")
	}
	return nil
}

func (d *dockerRuntime) List(ctx context.Context) (map[string]Instance, error) {
	filter, _ := json.Marshal(map[string][]string{"label": {ownerKey + "=" + d.owner}})
	var rows []struct {
		ID, ImageID, State string
		Created            int64
		Labels             map[string]string
		Ports              []struct {
			IP, Type                string
			PrivatePort, PublicPort int
		}
	}
	if err := d.call(ctx, "GET", "/containers/json?all=1&filters="+url.QueryEscape(string(filter)), nil, &rows); err != nil {
		return nil, err
	}
	result := map[string]Instance{}
	for _, row := range rows {
		uid := row.Labels[podKey]
		if uid == "" || row.Labels[ownerKey] != d.owner || len(row.ID) != 64 {
			continue
		}
		attempt, err := strconv.ParseInt(row.Labels[restartKey], 10, 32)
		if err != nil {
			continue
		}
		i := Instance{UID: uid, ID: "docker://" + row.ID, ImageID: row.ImageID, Running: row.State == "running", Attempt: int32(attempt), Started: time.Unix(row.Created, 0)}
		for _, port := range row.Ports {
			if port.Type == "tcp" && port.PrivatePort == 80 && port.IP == "127.0.0.1" && port.PublicPort > 0 {
				i.Address = net.JoinHostPort(port.IP, strconv.Itoa(port.PublicPort))
			}
		}
		result[uid] = i
	}
	return result, nil
}

func (d *dockerRuntime) pull(ctx context.Context, image string) error {
	repo, digest, ok := strings.Cut(image, "@")
	if !ok {
		return errors.New("expected immutable image")
	}
	query := url.Values{"fromImage": {repo}, "tag": {digest}, "platform": {"linux/amd64"}}
	rc, err := d.request(ctx, "POST", "/images/create?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	defer rc.Close()
	decoder := json.NewDecoder(rc)
	for {
		var event struct{ Error string }
		err = decoder.Decode(&event)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
	}
}

func (d *dockerRuntime) Start(ctx context.Context, w Workload) error {
	labels := map[string]string{ownerKey: d.owner, podKey: w.UID, restartKey: fmt.Sprint(w.Attempt)}
	request := map[string]any{
		"Image": w.Image, "Labels": labels,
		"ExposedPorts": map[string]any{"80/tcp": struct{}{}},
		"HostConfig": map[string]any{
			"PortBindings": map[string]any{"80/tcp": []any{map[string]string{"HostIp": "127.0.0.1", "HostPort": "0"}}},
			"SecurityOpt":  []string{"no-new-privileges"}, "Memory": 128 << 20, "NanoCpus": 1_000_000_000,
			"PidsLimit": 128, "LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{"max-size": "4m", "max-file": "2"}},
		},
	}
	var created struct{ ID string }
	path := "/containers/create?platform=linux%2Famd64&name=" + url.QueryEscape("winkube-"+d.owner+"-"+w.UID)
	err := d.call(ctx, "POST", path, request, &created)
	if errors.Is(err, errMissing) {
		if err = d.pull(ctx, w.Image); err != nil {
			return err
		}
		err = d.call(ctx, "POST", path, request, &created)
	}
	if err != nil {
		return err
	}
	if len(created.ID) != 64 {
		return errors.New("missing Docker container ID")
	}
	return d.call(ctx, "POST", "/containers/"+created.ID+"/start", nil, nil)
}

func (d *dockerRuntime) Remove(ctx context.Context, i Instance) error {
	err := d.call(ctx, "DELETE", "/containers/"+strings.TrimPrefix(i.ID, "docker://")+"?force=1&v=1", nil, nil)
	if errors.Is(err, errMissing) {
		return nil
	}
	return err
}

func (d *dockerRuntime) Dial(ctx context.Context, i Instance, port int32) (net.Conn, error) {
	if port != 80 || i.Address == "" {
		return nil, errors.New("only the Pod HTTP port 80 is published")
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	return dialer.DialContext(ctx, "tcp", i.Address)
}

func (d *dockerRuntime) Logs(ctx context.Context, i Instance, o LogOptions, out io.Writer) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "follow": {strconv.FormatBool(o.Follow)}, "tail": {o.Tail}, "timestamps": {strconv.FormatBool(o.Timestamps)}, "since": {strconv.FormatInt(o.Since, 10)}}
	rc, err := d.request(ctx, "GET", "/containers/"+strings.TrimPrefix(i.ID, "docker://")+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer rc.Close()
	return copyLogFrames(out, rc)
}

// Docker multiplexes stdout and stderr with an eight-byte header for non-TTY containers.
func copyLogFrames(out io.Writer, in io.Reader) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(in, header[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if header[0] != 1 && header[0] != 2 {
			return errors.New("unexpected Docker stream")
		}
		if _, err := io.CopyN(out, in, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
		if f, ok := out.(http.Flusher); ok {
			f.Flush()
		}
	}
}
