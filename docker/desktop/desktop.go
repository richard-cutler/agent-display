// Package desktop holds the Dockerfile of the Docker backend's desktop
// image, embedded so that the binary can build the image without the
// repository.
package desktop

import _ "embed"

// Dockerfile is docker/desktop/Dockerfile.
//
//go:embed Dockerfile
var Dockerfile []byte
