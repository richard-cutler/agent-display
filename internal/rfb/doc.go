// Package rfb is the RFB (VNC) code shared by the dashboard and the CLI:
//
//   - Bridge relays one browser viewer's RFB stream to a desktop's VNC
//     socket, filtering what the browser sends (view-only, the encoding
//     filter that keeps noVNC off data: URLs, the update request clamp,
//     size limits) and checking what the server sends.
//   - Grab, EncodePNG and Shoot take a screenshot as a minimal RFB client
//     over the VNC socket, so no capture tool is needed.
//   - DialSocket connects to a VNC socket after checking its owner.
//
// The package does not know about WebSockets. The dashboard wraps the
// WebSocket as a net.Conn (websocket.NetConn) and passes it to Bridge.
//
// rfbtest has a fake VNC server for other packages' tests.
package rfb
