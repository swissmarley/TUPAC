package api

import (
	"fmt"
	"os"
	"sort"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/pkg/types"
)

func tptr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func toSandbox(sb *sandbox.Sandbox) types.Sandbox {
	sp := sb.Spec
	out := types.Sandbox{
		ID: sb.ID, Name: sp.Name, OS: string(sp.OS), State: string(sb.State), StateReason: sb.StateReason,
		DesiredState: string(sb.DesiredState), Image: sp.Image,
		Resources:  types.Resources{CPU: sp.Resources.CPU, MemoryMiB: sp.Resources.MemoryMiB, DiskGiB: sp.Resources.DiskGiB},
		Network:    types.Network{Profile: string(sp.Network.Profile), Egress: toEgress(sp.Network.Egress)},
		Toolchains: sp.Toolchains, Labels: sp.Labels, Rosetta: sp.Rosetta,
		Lifecycle: types.Lifecycle{TTL: types.Duration(sp.Lifecycle.TTL), AutoSleepAfter: types.Duration(sp.Lifecycle.AutoSleepAfter),
			RestartPolicy: sp.Lifecycle.RestartPolicy, WakeOnRequest: sp.Lifecycle.WakeOnRequest},
		Scheduling: types.Scheduling{OnCapacity: sp.Scheduling.OnCapacity, QueueTimeout: types.Duration(sp.Scheduling.QueueTimeout),
			Priority: sp.Scheduling.Priority, Node: sp.Scheduling.Node},
		GuestIP: sb.GuestIP, NodeID: sb.NodeID, CreatedAt: sb.CreatedAt.UTC(), UpdatedAt: sb.UpdatedAt.UTC(),
		ExpiresAt: tptr(sb.ExpiresAt), LastActivityAt: tptr(sb.LastActivity), StartedAt: tptr(sb.StartedAt),
	}
	if r := sb.Restarts; r.Count > 0 || !r.NextAt.IsZero() {
		out.Restarts = &types.RestartStatus{Count: r.Count, NextAt: tptr(r.NextAt), LastError: r.LastError}
	}
	for _, m := range sp.Mounts {
		out.Mounts = append(out.Mounts, types.Mount{Volume: m.Volume, HostPath: m.HostPath, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	for k := range sp.Env {
		out.EnvKeys = append(out.EnvKeys, k)
	}
	sort.Strings(out.EnvKeys)
	if sp.Source != nil {
		out.Source = &types.Source{Snapshot: sp.Source.Snapshot}
	}
	return out
}

func fromCreate(req types.CreateSandboxRequest) sandbox.Spec {
	sp := sandbox.Spec{
		Name: req.Name, Image: req.Image, OS: sandbox.OS(req.OS),
		Resources:  sandbox.Resources{CPU: req.Resources.CPU, MemoryMiB: req.Resources.MemoryMiB, DiskGiB: req.Resources.DiskGiB},
		Network:    sandbox.Network{Profile: sandbox.NetworkProfile(req.Network.Profile), Egress: fromEgress(req.Network.Egress)},
		Toolchains: req.Toolchains, Env: req.Env, Labels: req.Labels, Rosetta: req.Rosetta,
		Lifecycle: sandbox.Lifecycle{TTL: req.Lifecycle.TTL.D(), AutoSleepAfter: req.Lifecycle.AutoSleepAfter.D(),
			RestartPolicy: req.Lifecycle.RestartPolicy, WakeOnRequest: req.Lifecycle.WakeOnRequest},
		Scheduling: sandbox.Scheduling{OnCapacity: req.Scheduling.OnCapacity, QueueTimeout: req.Scheduling.QueueTimeout.D(),
			Priority: req.Scheduling.Priority, Node: req.Scheduling.Node},
	}
	for _, m := range req.Mounts {
		sp.Mounts = append(sp.Mounts, sandbox.Mount{Volume: m.Volume, HostPath: m.HostPath, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if req.Source != nil && req.Source.Snapshot != "" {
		sp.Source = &sandbox.Source{Snapshot: req.Source.Snapshot}
	}
	for _, p := range req.Previews {
		sp.Previews = append(sp.Previews, sandbox.PreviewSpec{Port: p.Port, Access: p.Access})
	}
	return sp
}

func toEgress(e sandbox.Egress) *types.Egress {
	if len(e.Allow)+len(e.Deny) == 0 && !e.LogConnections {
		return nil
	}
	return &types.Egress{Allow: e.Allow, Deny: e.Deny, LogConnections: e.LogConnections}
}

func fromEgress(e *types.Egress) sandbox.Egress {
	if e == nil {
		return sandbox.Egress{}
	}
	return sandbox.Egress{Allow: e.Allow, Deny: e.Deny, LogConnections: e.LogConnections}
}

func toPreview(p *sandbox.Preview) types.Preview {
	return types.Preview{ID: p.ID, SandboxID: p.SandboxID, Port: p.Port, Access: p.Access, Hostname: p.Hostname, URL: p.URL, CreatedAt: p.CreatedAt.UTC()}
}

func toSnapshot(sn *sandbox.Snapshot) types.Snapshot {
	return types.Snapshot{ID: sn.ID, SandboxID: sn.SandboxID, Name: sn.Name, OS: string(sn.OS), Image: sn.Image,
		Resources: types.Resources{CPU: sn.Resources.CPU, MemoryMiB: sn.Resources.MemoryMiB, DiskGiB: sn.Resources.DiskGiB},
		HasMemory: sn.HasMemory, SizeBytes: sn.SizeBytes, CreatedAt: sn.CreatedAt.UTC()}
}

func toImage(i image.Image) types.Image {
	out := types.Image{Ref: i.Ref, Digest: i.Digest, OS: i.OS, Arch: i.Arch, SizeBytes: i.SizeBytes, PulledAt: i.PulledAt.UTC(), LastUsed: tptr(i.LastUsed)}
	if i.MacOS != nil {
		out.Source = i.MacOS.Source
	}
	return out
}

func toKey(k state.APIKey) types.APIKey {
	return types.APIKey{ID: k.ID, Name: k.Name, Scopes: k.Scopes, Selector: k.Selector, CreatedBy: k.CreatedBy,
		CreatedAt: k.CreatedAt.UTC(), ExpiresAt: tptr(k.ExpiresAt), LastUsedAt: tptr(k.LastUsedAt), RevokedAt: tptr(k.RevokedAt)}
}

func toEvent(e state.Event) types.Event {
	return types.Event{Seq: e.Seq, Time: e.Time.UTC(), Type: e.Type, Subject: e.Subject, Actor: e.Actor, Payload: e.Payload}
}

func toFileInfo(f *agentv1.FileInfo) types.FileInfo {
	return types.FileInfo{Name: f.Name, Path: f.Path, Size: f.Size, Mode: fmt.Sprintf("%04o", os.FileMode(f.Mode).Perm()),
		ModTime: time.Unix(f.MtimeUnix, 0).UTC(), IsDir: f.IsDir, IsSymlink: f.IsSymlink, LinkTarget: f.LinkTarget}
}
