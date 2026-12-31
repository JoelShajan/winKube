package external

import (
	"context"

	"github.com/JoelShajan/winKube/internal/selinux"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
)

// CRI v1 allows optional RuntimeConditions. This extension is an explicit
// guarantee across all handlers, including the default. RuntimeReady alone
// says nothing about the Linux kernel's mode or the active runtime policy.
const enforcingCondition = "winkube.local/SELinuxEnforcing"

func enforcing(resp *cri.StatusResponse) bool {
	found := false
	for _, condition := range resp.GetStatus().GetConditions() {
		if condition.GetType() == enforcingCondition {
			if found || !condition.Status {
				return false
			}
			found = true
		}
	}
	return found
}

// A status snapshot can go stale. The service is responsible for refusing
// each operation if enforcement changes after this check.
func (c *client) requireEnforcement(ctx context.Context) error {
	if c.features.SELinux {
		resp, err := c.Status(ctx, &cri.StatusRequest{})
		if err == nil && enforcing(resp) {
			return nil
		}
	}
	return status.Error(codes.FailedPrecondition, "external runtime cannot confirm SELinux enforcement")
}

// StartContainer verifies enforcement again after the runtime allocates a
// labeled container. Keep the check on retries until removal.
func (c *client) StartContainer(ctx context.Context, r *cri.StartContainerRequest, opts ...grpc.CallOption) (*cri.StartContainerResponse, error) {
	id := r.GetContainerId()
	if _, ok := c.labeled.Load(id); ok {
		if err := c.requireEnforcement(ctx); err != nil {
			return nil, err
		}
	}
	return c.RuntimeServiceClient.StartContainer(ctx, r, opts...)
}

func (c *client) checkLabels(ctx context.Context, pod, member *cri.SELinuxOption) error {
	if pod == nil && member == nil {
		return nil
	}
	for _, opts := range []*cri.SELinuxOption{pod, member} {
		if err := selinux.Check(opts); err != nil {
			return err
		}
	}
	return c.requireEnforcement(ctx)
}
