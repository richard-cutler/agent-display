# Third-party notices

agent-display is under the MIT license (see [LICENSE](LICENSE)). The release binary also contains the software below. Each release ships the license texts for the frontend components as `LICENSE.noVNC.txt`, `LICENSE.MPL-2.0` and `LICENSE.pako.txt`.

## In the dashboard frontend

The frontend is bundled into one set of files and embedded in the binary.

| Component | Version | License | Source |
| --- | --- | --- | --- |
| noVNC | 1.7.0 | MPL-2.0 | https://github.com/novnc/noVNC |
| pako | the copy noVNC 1.7.0 vendors, based on pako 1.0.3 | MIT | https://github.com/nodeca/pako |

noVNC is Copyright (C) 2022 The noVNC authors. The frontend uses noVNC's core library, which is under the Mozilla Public License 2.0. Its source is available at the URL above.

pako is Copyright (C) 2014-2016 by Vitaly Puzrin. It is bundled inside noVNC, which uses it for compression.

## Go modules

| Module | Version | License |
| --- | --- | --- |
| [github.com/BurntSushi/toml](https://github.com/BurntSushi/toml) | v1.6.0 | MIT |
| [github.com/coder/websocket](https://github.com/coder/websocket) | v1.8.15 | ISC |
| [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys) | v0.41.0 | BSD-3-Clause |

The binary also contains the Go standard library and runtime, which are under a BSD-3-Clause license.

## Test fixtures

These are in the repository and are not part of the binary.

| File | What it is | License |
| --- | --- | --- |
| `internal/sessenv/testdata/npm-open-11.0.4-xdg-open` | `xdg-open` from xdg-utils, as shipped in the npm package `open` 11.0.4 | MIT, with the copyright notice in the file |
