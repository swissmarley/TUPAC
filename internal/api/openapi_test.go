package api

import (
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	openapispec "github.com/swissmarley/tupac/api/openapi"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/logging"
)

// TestOpenAPIMatchesRoutes keeps the spec and the server in lockstep: every registered route
// is documented with its method, and every documented operation is served.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	var doc struct {
		OpenAPI string                            `yaml:"openapi"`
		Paths   map[string]map[string]interface{} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(openapispec.Spec, &doc); err != nil {
		t.Fatalf("spec is not valid YAML: %v", err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.1") {
		t.Fatalf("expected OpenAPI 3.1, got %q", doc.OpenAPI)
	}
	documented := map[string]bool{}
	for path, ops := range doc.Paths {
		for method := range ops {
			switch method {
			case "get", "post", "put", "patch", "delete":
				documented[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	s := New(nil, nil, nil, nil, config.DefaultUser(), logging.Discard())
	served := map[string]bool{}
	for _, r := range s.Routes() {
		served[r.Method+" "+r.Path] = true
	}
	var missing, extra []string
	for k := range served {
		if !documented[k] {
			missing = append(missing, k)
		}
	}
	for k := range documented {
		if !served[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("routes missing from the OpenAPI spec:\n  %s", strings.Join(missing, "\n  "))
	}
	if len(extra) > 0 {
		t.Errorf("documented operations with no route:\n  %s", strings.Join(extra, "\n  "))
	}
	if len(served) < 40 {
		t.Errorf("only %d routes registered", len(served))
	}
}

// TestEveryRouteRequiresAuthExceptPublic guards against accidentally public endpoints.
func TestEveryRouteRequiresAuthExceptPublic(t *testing.T) {
	public := map[string]bool{"GET /v1/health": true, "GET /v1/openapi.yaml": true, "GET /v1/ca.crt": true, "POST /v1/ui/login": true, "POST /v1/ui/logout": true}
	s := New(nil, nil, nil, nil, config.DefaultUser(), logging.Discard())
	for _, r := range s.Routes() {
		key := r.Method + " " + r.Path
		if (r.Scope == "-") != public[key] {
			t.Errorf("%s: unexpected auth requirement %q", key, r.Scope)
		}
		if strings.HasPrefix(r.Path, "/v1/admin/") && r.Scope != "admin" {
			t.Errorf("%s must require the admin scope", key)
		}
	}
}
