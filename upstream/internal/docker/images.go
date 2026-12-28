package docker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"

	"github.com/JoelShajan/winKube/internal/contract"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

type imageInfo struct {
	ID, Os, Architecture string
	Size                 uint64
	Config               struct {
		ExposedPorts map[string]any
		User         string
	}
}

func (d *dockerRuntime) inspectImage(ctx context.Context, ref string) (imageInfo, error) {
	var i imageInfo
	err := d.call(ctx, "GET", "/images/"+url.PathEscape(ref)+"/json", nil, &i)
	return i, err
}

// ImageStatus reports a cache miss when only the image index remains.
func (d *dockerRuntime) ImageStatus(ctx context.Context, r *cri.ImageStatusRequest) (*cri.ImageStatusResponse, error) {
	i, err := d.inspectImage(ctx, r.Image.Image)
	if errors.Is(err, errMissing) {
		return &cri.ImageStatusResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	// Docker can retain an index after evicting all runnable platform layers.
	if i.Os == "" || i.Architecture == "" {
		return &cri.ImageStatusResponse{}, nil
	}
	return &cri.ImageStatusResponse{Image: &cri.Image{Id: i.ID, Size: i.Size}}, nil
}

// PullImage fetches the requested Linux image with the supplied registry identity.
func (d *dockerRuntime) PullImage(ctx context.Context, r *cri.PullImageRequest) (*cri.PullImageResponse, error) {
	repo, tag, _, err := contract.Image(r.Image.Image)
	if err != nil {
		return nil, err
	}
	q := url.Values{"fromImage": {repo}, "tag": {tag}, "platform": {"linux/amd64"}}
	hdr := map[string]string{}
	if a := r.Auth; a != nil {
		data, _ := json.Marshal(map[string]string{"username": a.Username, "password": a.Password, "serveraddress": a.ServerAddress, "auth": a.Auth, "identitytoken": a.IdentityToken, "registrytoken": a.RegistryToken})
		hdr["X-Registry-Auth"] = base64.URLEncoding.EncodeToString(data)
	}
	stream, err := d.send(ctx, "POST", "/images/create?"+q.Encode(), nil, hdr)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	dec := json.NewDecoder(stream)
	for {
		var event struct{ Error string }
		err = dec.Decode(&event)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if event.Error != "" {
			return nil, errors.New("registry refused pull or image unavailable")
		}
	}
	i, err := d.inspectImage(ctx, r.Image.Image)
	if err != nil {
		return nil, err
	}
	return &cri.PullImageResponse{ImageRef: i.ID}, nil
}
