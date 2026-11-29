package agent

import (
	"context"
	"sort"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

// ListPorts implements agentv1.AgentServer.
func (s *Server) ListPorts(ctx context.Context, _ *agentv1.Empty) (*agentv1.ListPortsResponse, error) {
	ports, err := listeningPorts(ctx)
	if err != nil {
		return nil, err
	}
	// One entry per (port, protocol, address); stable order.
	seen := map[string]bool{}
	out := ports[:0]
	for _, p := range ports {
		k := p.Protocol + "|" + p.Address + "|" + itoa(int(p.Port))
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Protocol < out[j].Protocol
	})
	return &agentv1.ListPortsResponse{Ports: out}, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
