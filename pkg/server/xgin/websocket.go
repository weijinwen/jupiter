package xgin

import (
	"io"
	"net"
	"net/http"
	"time"

	"github.com/gorilla/websocket"
)

// WebSocketConn websocket conn, see websocket.Conn
type WebSocketConn interface {
	Subprotocol() string
	Close() error
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
	WriteControl(messageType int, data []byte, deadline time.Time) error
	NextWriter(messageType int) (io.WriteCloser, error)
	WritePreparedMessage(pm *websocket.PreparedMessage) error
	WriteMessage(messageType int, data []byte) error
	SetWriteDeadline(t time.Time) error
	NextReader() (messageType int, r io.Reader, err error)
	ReadMessage() (messageType int, p []byte, err error)
	SetReadDeadline(t time.Time) error
	SetReadLimit(limit int64)
	CloseHandler() func(code int, text string) error
	SetCloseHandler(h func(code int, text string) error)
	PingHandler() func(appData string) error
	SetPingHandler(h func(appData string) error)
	PongHandler() func(appData string) error
	SetPongHandler(h func(appData string) error)
	UnderlyingConn() net.Conn
	EnableWriteCompression(enable bool)
	SetCompressionLevel(level int) error
}

// WebSocketFunc ..
type WebSocketFunc func(WebSocketConn, error)

const (
	defaultWSHandshakeTimeout       = 10 * time.Second
	defaultWSReadLimit        int64 = 1 << 20
)

// WebSocket ..
type WebSocket struct {
	Pattern string
	Handler WebSocketFunc
	*websocket.Upgrader
	Header    http.Header
	ReadLimit int64
}

// Upgrade get upgrage request
func (ws *WebSocket) Upgrade(w http.ResponseWriter, r *http.Request) {
	if ws == nil || ws.Handler == nil {
		return
	}
	upgrader := ws.Upgrader
	if upgrader == nil {
		upgrader = &websocket.Upgrader{HandshakeTimeout: defaultWSHandshakeTimeout}
	}
	var header http.Header
	if ws.Header != nil {
		header = ws.Header.Clone()
	}
	conn, err := upgrader.Upgrade(w, r, header)
	if err == nil {
		if ws.ReadLimit > 0 {
			conn.SetReadLimit(ws.ReadLimit)
		}
		defer conn.Close()
	}
	ws.Handler(conn, err)
}

// WebSocketOption ..
type WebSocketOption func(*WebSocket)

// WebSocketOptions ..
func WebSocketOptions(pattern string, handler WebSocketFunc, opts ...WebSocketOption) *WebSocket {
	ws := &WebSocket{
		Pattern:   pattern,
		Handler:   handler,
		Upgrader:  &websocket.Upgrader{HandshakeTimeout: defaultWSHandshakeTimeout},
		ReadLimit: defaultWSReadLimit,
	}
	for _, opt := range opts {
		opt(ws)
	}
	return ws
}
