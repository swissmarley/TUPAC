package api

import "github.com/swissmarley/tupac/internal/auth"

func (s *Server) registerRoutes() {
	// System
	s.handle("GET", "/v1/health", "-", s.health)
	s.handle("GET", "/v1/openapi.yaml", "-", s.openapi)
	s.handle("GET", "/v1/info", "", s.info)
	s.handle("GET", "/v1/capacity", auth.ScopeNodeRead, s.capacity)
	s.handle("GET", "/v1/events", auth.ScopeSandboxRead, s.events)
	s.handle("GET", "/v1/metrics", auth.ScopeAdmin, s.metrics)
	s.handle("GET", "/v1/admin/kill-switch", auth.ScopeAdmin, s.killSwitchGet)
	s.handle("POST", "/v1/admin/kill-switch", auth.ScopeAdmin, s.killSwitchEngage)
	s.handle("DELETE", "/v1/admin/kill-switch", auth.ScopeAdmin, s.killSwitchRelease)

	// Keys
	s.handle("GET", "/v1/keys", auth.ScopeKeyAdmin, s.listKeys)
	s.handle("POST", "/v1/keys", auth.ScopeKeyAdmin, s.idempotent(s.createKey))
	s.handle("DELETE", "/v1/keys/{id}", auth.ScopeKeyAdmin, s.revokeKey)

	// Images
	s.handle("GET", "/v1/images", auth.ScopeImageRead, s.listImages)
	s.handle("POST", "/v1/images", auth.ScopeImageWrite, s.idempotent(s.pullImage))
	s.handle("POST", "/v1/images/prune", auth.ScopeImageWrite, s.pruneImages)
	s.handle("GET", "/v1/images/{id}", auth.ScopeImageRead, s.getImage)
	s.handle("DELETE", "/v1/images/{id}", auth.ScopeImageWrite, s.deleteImage)
	s.handle("POST", "/v1/images/{id}/seal", auth.ScopeImageWrite, s.sealImage)
	s.handle("GET", "/v1/operations/{id}", auth.ScopeImageRead, s.getOperation)

	// Sandboxes
	s.handle("POST", "/v1/sandboxes", auth.ScopeSandboxWrite, s.idempotent(s.createSandbox))
	s.handle("GET", "/v1/sandboxes", auth.ScopeSandboxRead, s.listSandboxes)
	s.handle("GET", "/v1/sandboxes/{id}", auth.ScopeSandboxRead, s.getSandbox)
	s.handle("PATCH", "/v1/sandboxes/{id}", auth.ScopeSandboxWrite, s.patchSandbox)
	s.handle("DELETE", "/v1/sandboxes/{id}", auth.ScopeSandboxWrite, s.deleteSandbox)
	s.handle("POST", "/v1/sandboxes/{id}/start", auth.ScopeSandboxWrite, s.lifecycle("start"))
	s.handle("POST", "/v1/sandboxes/{id}/stop", auth.ScopeSandboxWrite, s.lifecycle("stop"))
	s.handle("POST", "/v1/sandboxes/{id}/sleep", auth.ScopeSandboxWrite, s.lifecycle("sleep"))
	s.handle("POST", "/v1/sandboxes/{id}/wake", auth.ScopeSandboxWrite, s.lifecycle("start"))
	s.handle("GET", "/v1/sandboxes/{id}/logs", auth.ScopeSandboxRead, s.sandboxLogs)
	s.handle("GET", "/v1/sandboxes/{id}/stats", auth.ScopeSandboxRead, s.sandboxStats)

	// Exec & processes
	s.handle("POST", "/v1/sandboxes/{id}/exec", auth.ScopeSandboxExec, s.exec)
	s.handle("GET", "/v1/sandboxes/{id}/exec/ws", auth.ScopeSandboxExec, s.execWS)
	s.handle("POST", "/v1/sandboxes/{id}/processes", auth.ScopeSandboxExec, s.idempotent(s.startProcess))
	s.handle("GET", "/v1/sandboxes/{id}/processes", auth.ScopeSandboxExec, s.listProcesses)
	s.handle("GET", "/v1/sandboxes/{id}/processes/{pid}", auth.ScopeSandboxExec, s.getProcess)
	s.handle("DELETE", "/v1/sandboxes/{id}/processes/{pid}", auth.ScopeSandboxExec, s.killProcess)
	s.handle("GET", "/v1/sandboxes/{id}/processes/{pid}/logs", auth.ScopeSandboxExec, s.processLogs)

	// Files
	s.handle("GET", "/v1/sandboxes/{id}/files", auth.ScopeFilesRead, s.getFiles)
	s.handle("POST", "/v1/sandboxes/{id}/files", auth.ScopeFilesWrite, s.putFiles)
	s.handle("DELETE", "/v1/sandboxes/{id}/files", auth.ScopeFilesWrite, s.deleteFiles)
	s.handle("POST", "/v1/sandboxes/{id}/files/mkdir", auth.ScopeFilesWrite, s.mkdir)
	s.handle("POST", "/v1/sandboxes/{id}/files/move", auth.ScopeFilesWrite, s.move)

	// Snapshots
	s.handle("POST", "/v1/sandboxes/{id}/snapshot", auth.ScopeSnapshotWrite, s.idempotent(s.createSnapshot))
	s.handle("POST", "/v1/sandboxes/{id}/restore", auth.ScopeSnapshotWrite, s.restoreSnapshot)
	s.handle("GET", "/v1/snapshots", auth.ScopeSandboxRead, s.listSnapshots)
	s.handle("GET", "/v1/snapshots/{id}", auth.ScopeSandboxRead, s.getSnapshot)
	s.handle("DELETE", "/v1/snapshots/{id}", auth.ScopeSnapshotWrite, s.deleteSnapshot)

	// Networking, previews, remote access
	s.registerNetworkRoutes()

	// Cluster
	s.registerClusterRoutes()

	// Dashboard
	s.registerUIRoutes()
}
