package rotation

import (
	"context"

	"cpa-quota-manager/internal/cliproxy"
)

// hook runs f right after usage was read.
type hook struct {
	cliproxy.API
	f func()
}

func (h hook) ClaudeUsage(ctx context.Context, index string) (cliproxy.UpstreamResponse, error) {
	resp, err := h.API.ClaudeUsage(ctx, index)
	h.f()
	return resp, err
}
