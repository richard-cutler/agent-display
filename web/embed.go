// Package web embeds the built frontend (web/dist, from `pnpm build`).
//
// web/dist is in .gitignore except web/dist/.gitkeep, which is committed
// so that `go build` works on a fresh checkout before the frontend is
// built. `pnpm build` (web/scripts/build.ts) builds into a directory
// beside it, with .gitkeep, and swaps it into place. Without a build,
// FS has no index.html and the dashboard answers GET / with 503 "the
// frontend is not built".
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// FS returns the built frontend with index.html at its root.
func FS() fs.FS {
	sub, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}

// Built reports whether FS holds a built frontend (an index.html).
func Built() bool {
	_, err := fs.Stat(FS(), "index.html")
	return err == nil
}
