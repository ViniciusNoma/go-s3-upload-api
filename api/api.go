// Package api embeds the OpenAPI contract and the docs page into the binary.
package api

import _ "embed"

// Spec is the OpenAPI document served at /openapi.yaml.
//
//go:embed openapi.yaml
var Spec []byte

// DocsPage is the interactive API reference served at /docs.
//
//go:embed docs.html
var DocsPage []byte
