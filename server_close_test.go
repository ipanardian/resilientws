package resilientws

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPeerCloseWithoutReconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		manual bool
	}{
		{"reader-normal", websocket.CloseNormalClosure, false},
		{"reader-policy", websocket.ClosePolicyViolation, false},
		{"manual-normal", websocket.CloseNormalClosure, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const reason = "provider closing session"
			closed := make(chan error, 1)
			var attempts atomic.Int32
			url := localSocket(t, func(conn *websocket.Conn) {
				if attempts.Add(1) != 1 {
					t.Error("unexpected replacement handshake")
					return
				}
				closed <- closeFromPeer(conn, tc.code, reason)
			})
			ws := &Resws{RecBackoffMin: 20 * time.Millisecond, RecBackoffMax: 20 * time.Millisecond}
			if !tc.manual {
				ws.MessageHandler = func(int, []byte) {}
			}
			type notification struct {
				code      int
				reason    string
				connected bool
			}
			ended := make(chan notification, 2)
			ws.OnTerminalPeerClose(func(code int, reason string) {
				ended <- notification{code, reason, ws.IsConnected()}
			})
			defer ws.Close()
			ws.Dial(url)
			if tc.manual {
				if _, _, err := ws.ReadMessage(); err != nil {
					t.Fatalf("manual normal close returned %v, want nil for compatibility", err)
				}
			}
			if err := receive(t, closed, "peer close acknowledgment and transport shutdown"); err != nil {
				t.Fatal(err)
			}
			if got := receive(t, ended, "terminal peer close"); got != (notification{tc.code, reason, false}) {
				t.Fatalf("terminal peer close = %+v", got)
			}
			select {
			case got := <-ended:
				t.Fatalf("duplicate close callback = %+v", got)
			default:
			}
			ws.mu.RLock()
			connected, attached := ws.isConnected, ws.Conn != nil
			sessionCanceled := ws.session.ctx.Err() != nil
			ws.mu.RUnlock()
			if connected || attached || !sessionCanceled {
				t.Fatalf("connected=%t, socket attached=%t, session canceled=%t", connected, attached, sessionCanceled)
			}
			var closeErr *websocket.CloseError
			if err := ws.LastError(); !errors.As(err, &closeErr) || closeErr.Code != tc.code || closeErr.Text != reason {
				t.Fatalf("LastError=%v, want close %d with reason %q", err, tc.code, reason)
			}
			if err := ws.WriteMessage(websocket.TextMessage, []byte("after close")); !errors.Is(err, errNotConnected) {
				t.Fatalf("write after close: %v, want %v", err, errNotConnected)
			}
		})
	}
}

func TestManualReadJSONStillReconnectsOnPolicyViolation(t *testing.T) {
	var attempts atomic.Int32
	closed, replaced := make(chan error, 1), make(chan struct{})
	url := localSocket(t, func(conn *websocket.Conn) {
		if attempts.Add(1) == 1 {
			closed <- closeFromPeer(conn, websocket.ClosePolicyViolation, "policy")
			return
		}
		close(replaced)
		drainSocket(conn)
	})
	ws := &Resws{RecBackoffMin: 20 * time.Millisecond, RecBackoffMax: 20 * time.Millisecond}
	defer ws.Close()
	ws.Dial(url)
	var value any
	if err := ws.ReadJSON(&value); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("ReadJSON error = %v, want close 1008", err)
	}
	if err := receive(t, closed, "peer close acknowledgment and transport shutdown"); err != nil {
		t.Fatal(err)
	}
	receive(t, replaced, "manual read replacement")
}

func TestCloseCancelsNormalCloseReconnect(t *testing.T) {
	var attempts atomic.Int32
	closed, canceled := make(chan error, 1), make(chan struct{})
	url := localSocket(t, func(conn *websocket.Conn) {
		if attempts.Add(1) != 1 {
			t.Error("unexpected replacement after Close")
			return
		}
		closed <- closeFromPeer(conn, websocket.CloseNormalClosure, "rotation")
	})
	ws := &Resws{
		ReconnectOnNormalClose: true, MessageHandler: func(int, []byte) {},
		RecBackoffMin: 50 * time.Millisecond, RecBackoffMax: 50 * time.Millisecond,
	}
	ws.OnReconnecting(func(d time.Duration) {
		if d < ws.RecBackoffMin {
			t.Errorf("retry delay = %v, want at least %v", d, ws.RecBackoffMin)
		}
		ws.Close()
		close(canceled)
	})
	defer ws.Close()
	ws.Dial(url)
	if err := receive(t, closed, "peer close acknowledgment and transport shutdown"); err != nil {
		t.Fatal(err)
	}
	receive(t, canceled, "Close during reconnect")
	ws.lifecycleMu.Lock()
	ws.lifecycleMu.Unlock()
	if n := attempts.Load(); n != 1 {
		t.Fatalf("handshakes=%d, want 1", n)
	}
}

func closeFromPeer(conn *websocket.Conn, code int, reason string) error {
	deadline := time.Now().Add(time.Second)
	if err := conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), deadline); err != nil {
		return err
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, code) {
		return fmt.Errorf("close acknowledgment: got %v, want close %d", err, code)
	}
	if _, err := conn.UnderlyingConn().Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		return fmt.Errorf("transport still open after close %d: %v", code, err)
	}
	return nil
}

func TestProtocolPingWithoutCallback(t *testing.T) {
	pingReceived := make(chan struct{}, 1)
	url := localSocket(t, func(conn *websocket.Conn) {
		defaultPing := conn.PingHandler()
		conn.SetPingHandler(func(payload string) error {
			select {
			case pingReceived <- struct{}{}:
			default:
			}
			return defaultPing(payload)
		})
		drainSocket(conn)
	})
	ws := &Resws{
		EnableProtocolPing: true,
		PingInterval:       20 * time.Millisecond,
		MessageHandler:     func(int, []byte) {},
	}
	defer ws.Close()
	ws.Dial(url)
	receive(t, pingReceived, "protocol ping without PingHandler")
}
