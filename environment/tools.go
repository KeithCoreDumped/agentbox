// Package environment contains release-pinned host-side tool metadata.
package environment

import _ "embed"

// ToolsJSON is the same immutable fallback tool table published in manifests.
//
//go:embed tools.json
var ToolsJSON []byte
