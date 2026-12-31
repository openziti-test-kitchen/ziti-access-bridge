package zab

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/openziti-test-kitchen/ziti-access-bridge/config"
)

// serveSSHStream dials before returning 101: a denied Dial must never look
// like an established tunnel. The only input to the dial closure is the
// service pinned by the operator, never a URL, header or client address.
func serveSSHStream(w http.ResponseWriter, r *http.Request, dial func() (net.Conn, error)) {
	// Reject malformed handshakes before creating even a transient circuit.
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	origins := r.Header.Values("Origin")
	if r.Method != http.MethodGet || !websocket.IsWebSocketUpgrade(r) || r.Header.Get("Sec-WebSocket-Version") != "13" || err != nil || len(key) != 16 ||
		len(origins) > 1 || (len(origins) == 1 && !strings.EqualFold(origins[0], "https://"+r.Host)) {
		http.Error(w, "invalid SSH WebSocket upgrade", http.StatusBadRequest)
		return
	}
	upstream, err := dial()
	if err != nil {
		http.Error(w, "openziti service unreachable", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	upgrader := websocket.Upgrader{HandshakeTimeout: 10 * time.Second}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	// Browser SSH carries a byte stream in binary messages. Message boundaries
	// have no SSH meaning. Stream rather than buffering whole messages.
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			kind, reader, err := ws.NextReader()
			if err != nil || kind != websocket.BinaryMessage {
				return
			}
			if _, err = io.Copy(upstream, reader); err != nil {
				return
			}
		}
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32*1024)
		for {
			n, err := upstream.Read(buf)
			if n > 0 && ws.WriteMessage(websocket.BinaryMessage, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	// net/http does not own hijacked sockets. Either EOF (including a
	// revoked Ziti circuit) or server cancellation must unblock both pumps.
	remaining := 2
	select {
	case <-done:
		remaining--
	case <-r.Context().Done():
	}
	ws.Close()
	upstream.Close()
	for range remaining {
		<-done
	}
}

func (b *Bridge) sshHandler(cfg config.BrowserSSH) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(strings.TrimSuffix(r.Host, ":443"), cfg.Hostname) {
			http.NotFound(w, r)
			return
		}
		b.serve(w, r, cfg.Service)
	})
}

// A real HTTP/1.1 listener provides Hijacker for the WebSocket upgrade. The
// external tunnel connector must share this network namespace.
func (b *Bridge) listenSSH(ctx context.Context, cfg config.BrowserSSH) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(cfg.Port))))
	if err != nil {
		return err
	}
	return serveSSHListener(ctx, ln, b.sshHandler(cfg))
}

func serveSSHListener(parent context.Context, ln net.Listener, handler http.Handler) error {
	ctx, cancel := context.WithCancel(parent)
	// Close alone does not wait for handlers, especially hijacked sockets.
	// Late arrivals check cancellation under the same gate as the drain.
	var gate sync.RWMutex
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gate.RLock()
			defer gate.RUnlock()
			if ctx.Err() == nil {
				handler.ServeHTTP(w, r)
			}
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	err := server.Serve(ln)
	cancel()
	_ = server.Close()
	gate.Lock()
	gate.Unlock()
	if err == http.ErrServerClosed && parent.Err() != nil {
		return nil
	}
	return err
}
