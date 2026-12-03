// Package openapi embeds the TUPAC OpenAPI 3.1 document.
package openapi

import _ "embed"

// Spec is api/openapi/tupac.v1.yaml.
//
//go:embed tupac.v1.yaml
var Spec []byte
