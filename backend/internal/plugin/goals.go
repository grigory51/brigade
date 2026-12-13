package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/coding/goals"
)

// GoalsMethod is a host operation on the authenticated plugin channel, not
// an MCP tool exposed to the main agent or to the plugin's stdio server.
const GoalsMethod = "brigade/coding/goals"

func (r *Runtime) CoderGoals(ctx context.Context, parent *acp.Client, raw []byte) ([]byte, error) {
	if parent == nil || !parent.Alive() {
		return nil, errors.New("ACP agent unavailable")
	}
	var req goals.Request
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 100000 || decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid Coder goal request")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errRuntimeClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.goals == nil {
		board, err := goals.Open(parent)
		if err != nil {
			return nil, err
		}
		r.goals = board
	}
	return r.goals.Handle(req)
}
