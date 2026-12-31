package external

import (
	"context"
	"errors"

	"github.com/distribution/reference"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// Resolve a short name against the same registry used for pull credentials.
// Keep the original reference available to the runtime and its audit log.
func (c *client) image(image *cri.ImageSpec) error {
	ref, err := reference.ParseNormalizedNamed(image.GetImage())
	if err != nil {
		return errors.New("invalid image reference")
	}
	if image.UserSpecifiedImage == "" {
		image.UserSpecifiedImage = image.Image
	}
	image.Image = reference.TagNameOnly(ref).String()
	image.RuntimeHandler = c.config.Handler
	return nil
}

// ImageStatus treats a missing image as a cache miss for pull policy checks.
func (c *client) ImageStatus(ctx context.Context, r *cri.ImageStatusRequest, opts ...grpc.CallOption) (*cri.ImageStatusResponse, error) {
	if err := c.image(r.Image); err != nil {
		return nil, err
	}
	out, err := c.ImageServiceClient.ImageStatus(ctx, r, opts...)
	if status.Code(err) == codes.NotFound {
		return &cri.ImageStatusResponse{}, nil
	}
	return out, err
}

// PullImage uses the same registry and handler as the image lookup.
func (c *client) PullImage(ctx context.Context, r *cri.PullImageRequest, opts ...grpc.CallOption) (*cri.PullImageResponse, error) {
	if err := c.image(r.Image); err != nil {
		return nil, err
	}
	if err := c.configure(ctx, r.SandboxConfig, nil); err != nil {
		return nil, err
	}
	return c.ImageServiceClient.PullImage(ctx, r, opts...)
}
