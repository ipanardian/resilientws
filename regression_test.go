package resilientws

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func localSocket(t *testing.T, handler func(*websocket.Conn)) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		u := websocket.Upgrader{}
		conn, err := u.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http")
}

func drainSocket(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
		var zero T
		return zero
	}
}

func TestConcurrentWritesWithQueueAndDeadline(t *testing.T) {
	const senders = 6
	const each = 40
	var count atomic.Int32
	received := make(chan struct{})
	url := localSocket(t, func(conn *websocket.Conn) {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			if count.Add(1) == senders*each+1 {
				close(received)
			}
		}
	})
	ws := &Resws{WriteDeadline: time.Second, MessageQueueSize: 1}
	if err := ws.Send([]byte("offline")); err != nil {
		t.Fatal(err)
	}
	ws.Dial(url)
	defer ws.Close()

	var wg sync.WaitGroup
	for i := 0; i < senders; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < each; j++ {
				var err error
				switch j % 4 {
				case 0:
					err = ws.Send([]byte("send"))
				case 1:
					err = ws.SendJSON("send JSON")
				case 2:
					err = ws.WriteMessage(websocket.TextMessage, []byte("write"))
				case 3:
					err = ws.WriteJSON("write JSON")
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	receive(t, received, "all outbound frames")
}

func TestCloseCancelsHandshake(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if attempts.Add(1) != 1 {
			t.Error("unexpected extra handshake")
			return
		}
		close(started)
		select {
		case <-req.Context().Done():
			close(canceled)
		case <-release:
			u := websocket.Upgrader{}
			conn, err := u.Upgrade(w, req, nil)
			if err == nil {
				defer conn.Close()
				drainSocket(conn)
			}
		}
	}))
	defer server.Close()
	defer close(release)

	ws := &Resws{HandshakeTimeout: 10 * time.Second}
	ws.OnConnected(func(string) { t.Error("OnConnected after Close") })
	dialReturned := make(chan struct{})
	go func() {
		ws.Dial("ws" + strings.TrimPrefix(server.URL, "http"))
		close(dialReturned)
	}()
	receive(t, started, "opening handshake")
	ws.Close()
	receive(t, canceled, "provider observing handshake cancellation")
	receive(t, dialReturned, "Dial returning")
	if ws.IsConnected() {
		t.Fatal("connected after closing an in-flight handshake")
	}
}

func TestReconnectWithOneProviderSlot(t *testing.T) {
	t.Run("forced", func(t *testing.T) { testReconnectWithOneProviderSlot(t, false) })
	t.Run("normal-close", func(t *testing.T) { testReconnectWithOneProviderSlot(t, true) })
}

func testReconnectWithOneProviderSlot(t *testing.T, peerClose bool) {
	first := make(chan struct{}, 1)
	oldClosed := make(chan struct{}, 1)
	rejected := make(chan struct{}, 1)
	releaseSlot := make(chan struct{})
	slotReleased := make(chan struct{})
	answerRejection := make(chan struct{})
	reconnected := make(chan struct{}, 1)
	var active atomic.Bool
	var attempts atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := attempts.Add(1)
		if !active.CompareAndSwap(false, true) {
			if n == 2 {
				rejected <- struct{}{}
				select {
				case <-answerRejection:
				case <-req.Context().Done():
				}
			} else {
				t.Errorf("attempt %d while the provider slot is held", n)
			}
			http.Error(w, "max connections reached", http.StatusTooManyRequests)
			return
		}
		if n != 1 {
			defer active.Store(false)
		}
		u := websocket.Upgrader{}
		conn, err := u.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if peerClose {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, payload, err := conn.ReadMessage(); err != nil || string(payload) != "subscribe" {
				t.Errorf("handshake %d subscription: got %q, %v", n, payload, err)
				return
			}
			_ = conn.SetReadDeadline(time.Time{})
		}
		if n == 1 {
			first <- struct{}{}
			if peerClose {
				if err := closeFromPeer(conn, websocket.CloseNormalClosure, "provider rotation"); err != nil {
					t.Error(err)
				}
			} else {
				drainSocket(conn)
			}
			oldClosed <- struct{}{}
			<-releaseSlot
			active.Store(false)
			close(slotReleased)
			return
		}
		if peerClose {
			if err := conn.WriteMessage(websocket.TextMessage, []byte("fresh update")); err != nil {
				t.Error(err)
			}
		}
		reconnected <- struct{}{}
		drainSocket(conn)
	}))
	defer server.Close()
	var releaseOnce, answerOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlot) }) }
	answer := func() { answerOnce.Do(func() { close(answerRejection) }) }
	defer release()
	defer answer()

	ws := &Resws{HandshakeTimeout: 2 * time.Second, BackoffType: BackoffTypeFixed,
		RecBackoffMin: 150 * time.Millisecond, RecBackoffMax: time.Second}
	backoff := make(chan time.Duration, 4)
	updates := make(chan string, 1)
	if peerClose {
		ws.ReconnectOnNormalClose = true
		ws.SubscribeHandler = func() error {
			return ws.WriteMessage(websocket.TextMessage, []byte("subscribe"))
		}
		ws.MessageHandler = func(_ int, payload []byte) { updates <- string(payload) }
	}
	ws.OnReconnecting(func(d time.Duration) { backoff <- d })
	ws.Dial("ws" + strings.TrimPrefix(server.URL, "http"))
	defer ws.Close()
	receive(t, first, "first connection")
	var wg sync.WaitGroup
	triggerReconnects := func() {
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); ws.CloseAndReconnect() }()
		}
	}
	if !peerClose {
		triggerReconnects()
	}
	receive(t, oldClosed, "provider observing old connection close")
	receive(t, rejected, "provider rejecting a replacement while the slot is held")
	if peerClose {
		triggerReconnects()
	}
	wg.Wait()
	if n := attempts.Load(); n != 2 {
		t.Fatalf("got %d attempts while the replacement handshake was pending, want 2", n)
	}
	if peerClose {
		if d := receive(t, backoff, "backoff before first replacement"); d < ws.RecBackoffMin {
			t.Fatalf("initial retry delay = %v, want at least %v", d, ws.RecBackoffMin)
		}
	}
	release()
	receive(t, slotReleased, "provider releasing slot")
	answer()
	if d := receive(t, backoff, "retry backoff"); d < ws.RecBackoffMin {
		t.Fatalf("retry delay = %v, want at least %v", d, ws.RecBackoffMin)
	}
	receive(t, reconnected, "connection after provider releases slot")
	if peerClose {
		if got := receive(t, updates, "first update after resubscribe"); got != "fresh update" {
			t.Fatalf("received %q after resubscribe, want fresh update", got)
		}
	}
	if n := attempts.Load(); n != 3 {
		t.Fatalf("got %d total attempts, want 3", n)
	}
}

func TestCloseFromConnectionCallback(t *testing.T) {
	for _, kind := range []string{"message", "ping"} {
		t.Run(kind, func(t *testing.T) {
			var attempts atomic.Int32
			serverClosed := make(chan struct{}, 1)
			url := localSocket(t, func(conn *websocket.Conn) {
				if attempts.Add(1) != 1 {
					t.Error("unexpected replacement after Close")
				}
				if kind == "message" {
					if err := conn.WriteMessage(websocket.TextMessage, []byte("update")); err != nil {
						t.Error(err)
						return
					}
				}
				_, _, err := conn.ReadMessage()
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					t.Errorf("expected normal close, got %v", err)
				}
				serverClosed <- struct{}{}
			})

			returned := make(chan struct{}, 1)
			ws := &Resws{PingInterval: 10 * time.Millisecond}
			closeFromCallback := func() {
				ws.Close()
				returned <- struct{}{}
			}
			switch kind {
			case "message":
				ws.MessageHandler = func(int, []byte) { closeFromCallback() }
			case "ping":
				ws.PingHandler = closeFromCallback
			}
			ws.Dial(url)
			receive(t, returned, "Close returning from "+kind+" callback")
			receive(t, serverClosed, "provider observing close frame")
			if ws.IsConnected() {
				t.Fatal("connected after Close returned")
			}
			ws.Close()
		})
	}
}

func TestQueuedWriteFailureReconnectsAndRetainsOrder(t *testing.T) {
	var handshakes atomic.Int32
	received := make(chan string, 2)
	url := localSocket(t, func(conn *websocket.Conn) {
		if handshakes.Add(1) == 1 {
			drainSocket(conn)
			return
		}
		for i := 0; i < 2; i++ {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				t.Errorf("read replayed frame: %v", err)
				return
			}
			received <- string(msg)
		}
		drainSocket(conn)
	})

	ws := &Resws{MessageQueueSize: 2, WriteDeadline: time.Second}
	setup := make(chan error, 1)
	var connected atomic.Int32
	ws.OnConnected(func(string) {
		if connected.Add(1) != 1 {
			return
		}

		// A sent close frame makes Gorilla reject all subsequent data writes.
		// Leave reconnect detection to the queue worker (no reader or heartbeat).
		ws.mu.RLock()
		conn := ws.Conn
		ws.mu.RUnlock()
		err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""),
			time.Now().Add(time.Second))
		if err == nil {
			err = ws.Send([]byte("first"))
		}
		if err == nil {
			err = ws.Send([]byte("second"))
		}
		setup <- err
	})
	ws.Dial(url)
	defer ws.Close()

	if err := receive(t, setup, "messages queued on the failed socket"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first", "second"} {
		if got := receive(t, received, "replayed message"); got != want {
			t.Fatalf("replayed message = %q, want %q", got, want)
		}
	}
	if n := handshakes.Load(); n != 2 {
		t.Fatalf("got %d handshakes, want original and one replacement", n)
	}
}

func TestPongHandlerInitializedBeforeReader(t *testing.T) {
	received := make(chan struct{}, 1)
	url := localSocket(t, func(conn *websocket.Conn) {
		for i := 0; i < 32; i++ {
			if err := conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)); err != nil {
				return
			}
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte("ready")); err != nil {
			return
		}
		drainSocket(conn)
	})
	ws := &Resws{
		PingHandler: func() {},
		PongTimeout: time.Second,
		MessageHandler: func(int, []byte) {
			select {
			case received <- struct{}{}:
			default:
			}
		},
	}
	ws.Dial(url)
	defer ws.Close()
	receive(t, received, "message after pong frames")
}

func TestDefaultQueueSizeFromMain(t *testing.T) {
	url := localSocket(t, drainSocket)
	ws := &Resws{}
	ws.Dial(url)
	ws.Close()
	for i := 0; i < 100; i++ {
		if err := ws.Send([]byte("offline")); err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
	}
	if err := ws.Send([]byte("overflow")); err == nil {
		t.Fatal("expected queue full after 100 messages")
	}
}
