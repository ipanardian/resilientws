## Resilient WebSocket Client for Go
[![Status](https://img.shields.io/badge/status-beta-green.svg)](https://github.com/ipanardian/resilientws/releases)
[![Go](https://img.shields.io/badge/go-v1.22.x-blue.svg)](https://gitter.im/ipanardian/resilientws)
[![GitHub license](https://img.shields.io/badge/license-MIT-red.svg)](https://github.com/ipanardian/resilientws/blob/main/LICENSE)

`resilientws` is a lightweight and resilient WebSocket client library built in Go, designed for real-time data streaming applications that require automatic reconnection, subscription resumption, and heartbeat management.

## Feature
- *Connection Management* — Establish and maintain a resilient WebSocket connection using the provided configuration (Headers, TLSConfig, Proxy, Logger, PingInterval, PongTimeout, MessageQueueSize).
- *Automatic Reconnection* — Automatically reconnect to the WebSocket server if the connection is lost, with configurable retry intervals.
- *Production Ready Backoff* — Intelligent backoff strategy that applies to all reconnection scenarios, including after successful connections that later disconnect, preventing tight reconnection loops.
- *Subscribe Handler* — Invoke the SubscribeHandler function after each successful connection or reconnection event.
- *Message Handler* — Handle incoming messages from the WebSocket server.
- *Ping/Pong Mechanism* — Send ping messages at the configured PingInterval to keep the connection alive, using the PingHandler function.
- *Event Handling* — Provide callbacks for connection, reconnection, and error events (onConnected, onReconnecting, onError).
- *Message Queue* — Maintain a queue of messages to be sent when the connection is reestablished after a disconnection.
- *Connection Stability Monitoring* — Automatically resets backoff counters after connections remain stable for a configurable duration.

## Installation

```sh
go get github.com/ipanardian/resilientws
```

## Usage

### Basic Configuration

```go
ws := &resilientws.Resws{
    RecBackoffMin:            1 * time.Second,     // Minimum backoff duration
    RecBackoffMax:            30 * time.Second,    // Maximum backoff duration  
    RecBackoffFactor:         1.5,                // Backoff multiplier
    BackoffType:              resilientws.BackoffTypeJitter, // Backoff strategy
    MessageHandler: func(msgType int, msg []byte) {
        log.Printf("Received: %s", string(msg))
    },
}

ws.OnConnected(func(url string) {
    log.Printf("Connected to %s", url)
})

ws.OnReconnecting(func(duration time.Duration) {
    log.Printf("Reconnecting in %v", duration)
})

ws.OnError(func(err error) {
    log.Printf("Error: %v", err)
})

ws.Dial("wss://example.com/ws")
defer ws.Close()
```

Check the example directory for more detailed usage examples.

### Reconnecting with a single connection slot

A `Resws` instance closes its old socket before opening a replacement and
runs at most one handshake at a time. `CloseAndReconnect()` schedules a
replacement; requests while the client is already reconnecting do not start
more handshakes. If the provider has not freed the old slot yet and rejects
the next handshake, the client retries with backoff.

Call `Close()` before using `Dial()` to switch the instance to a different
endpoint. If several instances share a provider connection quota, coordinate
that quota in the application.

### Server close codes

When a read receives close code `1000` (normal closure) or `1008` (policy
violation), the client closes the socket, clears the connected state, and
stores a `*websocket.CloseError` with the peer's code and reason in
`LastError()`. The automatic reader ends the session for both codes by
default. Manual `ReadMessage()` and `ReadJSON()` retain their existing retry
policy for `1008`. Register `OnTerminalPeerClose(func(code int, reason string))`
to observe these closes when they end a session. The callback runs on the
reader after detaching the old socket and is not invoked for a local
`Close()` or for peer closes the client will retry. Schedule application
recovery outside the callback.

For a long-lived feed that should resume after `1000`, set
`ReconnectOnNormalClose: true` before calling `Dial()`. The client waits
at least `RecBackoffMin` before attempting a replacement and calls
`SubscribeHandler` after reconnecting. Calling `Close()` cancels the retry.

### Protocol keepalive

Set `EnableProtocolPing: true` before dialing to send WebSocket ping frames at
`PingInterval` without providing a `PingHandler`. An existing `PingHandler`
still enables pings and is called after each successful ping.

## License

[resilientws](https://github.com/ipanardian/resilientws) is licensed under the [MIT License](https://opensource.org/licenses/MIT).


`resilientws` inspired by [recws](https://github.com/recws-org/recws)
