// Package assets holds the files Freeflight ships inside its binary.
package assets

import _ "embed"

// Prompt is the system prompt (prompt.md).
//
//go:embed prompt.md
var Prompt string

// ModelMetadata is the bundled model catalog: context windows and reasoning efforts per service.
//
//go:embed model-metadata.json
var ModelMetadata []byte
