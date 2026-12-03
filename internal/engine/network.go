package engine

import (
	"context"
	"fmt"
	"net"
	"os"

	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/vmm"
)

// Network is the per-sandbox network the engine attaches VMs to (the netstack). It is nil
// in "nat" mode, where Virtualization.framework provides networking without policy.
type Network interface {
	Attach(sb *sandbox.Sandbox) error
	Detach(id string)
	SetPolicy(sb *sandbox.Sandbox) error
	CutEgress(on bool)
}

// PolicyFor builds the egress policy of a sandbox spec.
func PolicyFor(n sandbox.Network) (*netstack.Policy, error) {
	return netstack.NewPolicy(string(n.Profile), n.Egress.Allow, n.Egress.Deny, n.Egress.LogConnections)
}

// NetstackNetwork adapts netstack.Manager to the engine.
type NetstackNetwork struct {
	M          *netstack.Manager
	RuntimeDir string
}

// Attach implements Network.
func (n *NetstackNetwork) Attach(sb *sandbox.Sandbox) error {
	pol, err := PolicyFor(sb.Spec.Network)
	if err != nil {
		return err
	}
	p := vmm.RuntimePaths(n.RuntimeDir, sb.ID)
	if err := mkdirRuntime(p.Dir); err != nil {
		return err
	}
	_, err = n.M.Attach(sb.ID, p.Net, p.VMMNet, pol)
	return err
}

// Detach implements Network.
func (n *NetstackNetwork) Detach(id string) { n.M.Detach(id) }

// SetPolicy implements Network.
func (n *NetstackNetwork) SetPolicy(sb *sandbox.Sandbox) error {
	pol, err := PolicyFor(sb.Spec.Network)
	if err != nil {
		return err
	}
	return n.M.SetPolicy(sb.ID, pol)
}

// Diagnose summarizes a sandbox's link and DHCP activity ("" if it is not attached).
func (n *NetstackNetwork) Diagnose(id string) string {
	ep, err := n.M.Get(id)
	if err != nil {
		return ""
	}
	return ep.Summary()
}

// CutEgress implements Network.
func (n *NetstackNetwork) CutEgress(on bool) { n.M.CutEgress(on) }

func (e *Engine) attachNet(sb *sandbox.Sandbox) error {
	if e.Network == nil {
		return nil
	}
	if err := e.Network.Attach(sb); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	return nil
}

func (e *Engine) detachNet(id string) {
	if e.Network != nil {
		e.Network.Detach(id)
	}
}

// UpdateEgress replaces a sandbox's egress rules and applies them to the live network.
func (e *Engine) UpdateEgress(idOrName string, eg sandbox.Egress) (*sandbox.Sandbox, error) {
	sb, err := e.Mutate(idOrName, func(sb *sandbox.Sandbox) error {
		n := sb.Spec.Network
		n.Egress = eg
		if _, err := PolicyFor(n); err != nil {
			return sandbox.ErrInvalid(err)
		}
		sb.Spec.Network = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	if e.Network != nil && sb.State.HasVM() {
		if err := e.Network.SetPolicy(sb); err != nil {
			return sb, err
		}
	}
	e.emit("sandbox.egress.updated", sb.ID, eg)
	return sb, nil
}

func mkdirRuntime(dir string) error { return os.MkdirAll(dir, 0o700) }

// DialGuest implements GuestDialer.
func (n *NetstackNetwork) DialGuest(ctx context.Context, id string, port uint16) (net.Conn, error) {
	return n.M.DialGuest(ctx, id, port)
}
