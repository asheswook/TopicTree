// Package opencode holds the OpenCode plugin (opencode-topictree) so that topictree
// install opencode can write it out. The plugin itself is TypeScript; see
// README.md.
package opencode

import "embed"

// Files are the plugin's runtime files: package.json and src/index.ts.
//
//go:embed package.json src/index.ts
var Files embed.FS
