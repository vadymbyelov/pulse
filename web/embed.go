// Package web bundles the browser application as read-only binary resources.
// The executable therefore serves its UI without depending on the working
// directory or a separate frontend build server, much like resources in a JAR.
// The server exposes these files at /assets/ and serves index.html for app pages.
package web

import "embed"

// Files is the compiler-populated resource filesystem. The directive below
// is executable compiler metadata: keep it immediately associated with Files.
//
//go:embed index.html app.js style.css
var Files embed.FS
