package zab

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/openziti/edge-api/rest_model"
	"github.com/openziti/sdk-golang/v2/ziti"
	"github.com/stretchr/testify/require"

	"github.com/openziti-test-kitchen/ziti-access-bridge/config"
)

// Exercise a real HTTP upgrade with an in-memory raw service. The peer sees
// only binary payload bytes, never the handshake or access credentials.
func TestBrowserSSHStream(t *testing.T) {
	for _, end := range []string{"service", "browser", "cancel", "text"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bridge, peer := net.Pipe()
			defer peer.Close()
			defer bridge.Close()
			deadline := time.Now().Add(5 * time.Second)
			require.NoError(t, peer.SetDeadline(deadline))
			done := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				serveSSHStream(w, r.WithContext(ctx), func() (net.Conn, error) { return bridge, nil })
			}))
			defer server.Close()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/?ignored=1", http.Header{"Cookie": {"example=value"}})
			require.NoError(t, err)
			defer ws.Close()
			require.NoError(t, ws.SetReadDeadline(deadline))
			require.NoError(t, ws.SetWriteDeadline(deadline))
			banner := []byte("SSH-2.0-test\r\n")
			_, err = peer.Write(banner)
			require.NoError(t, err)
			kind, data, err := ws.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, websocket.BinaryMessage, kind)
			require.Equal(t, banner, data)
			raw := bytes.Repeat([]byte{0, 255, 1, 2}, 20000)
			sent := make(chan error, 1)
			go func() { sent <- ws.WriteMessage(websocket.BinaryMessage, raw) }()
			got := make([]byte, len(raw))
			_, err = io.ReadFull(peer, got)
			require.NoError(t, err)
			require.NoError(t, <-sent)
			require.Equal(t, raw, got)
			switch end {
			case "service":
				require.NoError(t, peer.Close())
				_, _, err = ws.ReadMessage()
				require.Error(t, err)
			case "browser":
				require.NoError(t, ws.Close())
			case "cancel":
				cancel()
			case "text":
				require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte("not SSH")))
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("relay did not exit")
			}
			if end != "service" {
				_, err = peer.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}

func TestSSHDialFailureBeforeUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveSSHStream(w, r, func() (net.Conn, error) { return nil, errors.New("private dial detail") })
	}))
	defer server.Close()
	_, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.Error(t, err)
	require.NotNil(t, res)
	defer res.Body.Close()
	require.Equal(t, http.StatusBadGateway, res.StatusCode)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NotContains(t, string(body), "private dial detail")
}

func TestSSHHandshakeBeforeDial(t *testing.T) {
	for _, tc := range []struct{ name, header, value string }{
		{"not an upgrade", "Upgrade", ""},
		{"bad key", "Sec-WebSocket-Key", "short"},
		{"wrong version", "Sec-WebSocket-Version", "12"},
		{"foreign origin", "Origin", "https://other.example.org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "http://ssh.example.org/", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set(tc.header, tc.value)
			rec := httptest.NewRecorder()
			called := false
			serveSSHStream(rec, req, func() (net.Conn, error) { called = true; return nil, errors.New("unexpected dial") })
			require.False(t, called)
			require.Equal(t, 400, rec.Code)
		})
	}
}

func TestSSHListenerBoundary(t *testing.T) {
	b := &Bridge{}
	handler := b.sshHandler(config.BrowserSSH{Hostname: "ssh.example.org", Service: "server-ssh"})
	for _, tc := range []struct {
		host string
		want int
	}{{"other.example.org", 404}, {"ssh.example.org:8443", 404}, {"ssh.example.org", 401}, {"SSH.example.org:443", 401}} {
		req := httptest.NewRequest("GET", "http://"+tc.host+"/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, tc.want, rec.Code)
	}
}

// The SDK owns the service cache. Model the interval between a pushed
// removal and the next discovery poll after the grant is restored.
type sshDiscovery struct {
	ziti.Context
	cached    bool
	refreshed string
	result    *rest_model.ServiceDetail
	err       error
}

func (s *sshDiscovery) GetService(string) (*rest_model.ServiceDetail, bool) {
	return s.result, s.cached
}
func (s *sshDiscovery) RefreshService(name string) (*rest_model.ServiceDetail, error) {
	s.refreshed = name
	return s.result, s.err
}
func TestSSHDiscovery(t *testing.T) {
	const service = "server-ssh"
	d := &sshDiscovery{result: &rest_model.ServiceDetail{}, cached: true}
	require.True(t, sshVisible(d, service))
	require.Empty(t, d.refreshed)
	d.cached = false
	require.True(t, sshVisible(d, service))
	require.Equal(t, service, d.refreshed)
	d.err = errors.New("refresh failed")
	require.False(t, sshVisible(d, service))
	d.err = nil
	d.result = nil
	require.False(t, sshVisible(d, service))
}

func TestSSHShutdownDrainsHandlers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	raw, peer := net.Pipe()
	defer peer.Close()
	defer raw.Close()
	done := make(chan error, 1)
	go func() {
		done <- serveSSHListener(ctx, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/pending" {
				close(entered)
				<-unblock
				return
			}
			serveSSHStream(w, r, func() (net.Conn, error) { return raw, nil })
		}))
	}()
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	defer ws.Close()
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/pending")
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("pending handler did not start")
	}
	cancel()
	peer.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	select {
	case <-done:
		t.Fatal("returned before pending handler")
	default:
	}
	close(unblock)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("listener failed to drain")
	}
}
