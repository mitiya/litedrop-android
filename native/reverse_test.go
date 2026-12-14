package mobile

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
)

func TestReverseKeepsPublicEndpointAfterVirtualAdapters(t *testing.T) {
	addresses := []string{
		"192.168.8.47:1234", "100.124.8.73:1234", "192.168.56.1:1234", "10.147.20.57:1234",
		"192.168.193.57:1234", "192.168.192.57:1234", "172.25.186.50:1234", "10.147.18.57:1234",
		"10.147.17.57:1234", "192.168.196.57:1234", "198.51.100.40:1234", "192.168.8.1:1234",
	}
	got := reverseAddresses(addresses)
	want := append([]string{addresses[10]}, addresses[:7]...)
	if !slices.Equal(got, want) {
		t.Fatalf("public endpoint must survive the address limit: %v", got)
	}
}

func TestReverseRetriesAndSuppliesDesktopWorkers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_ = listener.SetDeadline(time.Now().Add(5 * time.Second))
	file := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(file, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	source := newTestSource(t, file, false, 4)
	sess := session{File: source.file}
	token, key, err := createToken(sess)
	if err != nil {
		t.Fatal(err)
	}
	client := newReceiver(ctx, sess, token, key, "", nil)
	statuses := make(chan string, 10)
	signals := make(chan reverseSignal, 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		acceptReverse(ctx, signals, func(ctx context.Context, conn net.Conn) bool {
			return serveSender(ctx, conn, source, authLine(token), key, false, func(int64) {})
		}, func(status string) { statuses <- status }, nil)
	}()
	signals <- reverseSignal{author: "desktop", id: "addresses", createdAt: 1,
		nostrSignalMsg: nostrSignalMsg{Phase: "reverse_addrs", Addrs: []string{listener.Addr().String()}},
	}
	first, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// Drop the first connection before authentication to simulate a transient failure.
	_ = first.Close()
	accept := func() *transferStream {
		t.Helper()
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		stream, err := client.handshake(ctx, conn, bufio.NewReader(conn))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}
	finishStream(accept()) // PC closes the probe before starting the RANGE workers.

	if got := receiveStatus(t, ctx, statuses); got != "trying" {
		t.Fatalf("initial state: %s", got)
	}
	if got := receiveStatus(t, ctx, statuses); got != "connected" {
		t.Fatalf("after authenticated probe: %s", got)
	}
	streams := make([]*transferStream, 0, 6)
	for range 6 {
		streams = append(streams, accept()) // Keep all six sockets open together.
	}
	signals <- reverseSignal{author: "other-desktop", id: "relay", createdAt: 2,
		nostrSignalMsg: nostrSignalMsg{Phase: "switch_relay"},
	}
	if got := receiveStatus(t, ctx, statuses); got != "relayWithoutRequest" {
		t.Fatalf("fallback from another receiver: %s", got)
	}
	if err := streams[0].requestRange(0, 0); err != nil {
		t.Fatalf("another receiver's fallback closed this connection: %v", err)
	}
	signals <- reverseSignal{author: "desktop", id: "relay", createdAt: 3,
		nostrSignalMsg: nostrSignalMsg{Phase: "switch_relay"},
	}
	if got := receiveStatus(t, ctx, statuses); got != "relay" {
		t.Fatalf("fallback from the active receiver: %s", got)
	}
	closed := make(chan error, 1)
	go func() {
		_, err := streams[0].lines.ReadByte()
		closed <- err
	}()
	select {
	case err := <-closed:
		if err == nil {
			t.Fatal("reverse socket still open after fallback")
		}
	case <-time.After(time.Second):
		t.Fatal("fallback did not close the active reverse socket")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reverse loop waited for the signal channel to close")
	}
}

func TestReverseSubscriptionDeliversSignedRequestAndCloses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	senderKey := nostr.GeneratePrivateKey()
	sender, err := nostr.GetPublicKey(senderKey)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, sessionKeyLen)
	message := nostrSignalMsg{Phase: "reverse_addrs", Addrs: []string{"192.0.2.1:1234"}}
	data, _ := json.Marshal(message)
	content, err := nostrEncrypt(key, data)
	if err != nil {
		t.Fatal(err)
	}
	event := nostr.Event{Kind: nostrEventKind, CreatedAt: nostr.Now(), Content: content,
		Tags: nostr.Tags{{"d", sessionTag(key) + "-resp"}, {"p", sender}},
	}
	if err := event.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatal(err)
	}
	relayClosed := make(chan struct{})
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(relayClosed)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, body, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		req, ok := nostr.ParseMessage(string(body)).(*nostr.ReqEnvelope)
		if !ok || !req.Filters.Match(&event) {
			return
		}
		payload, _ := json.Marshal(nostr.EventEnvelope{SubscriptionID: &req.SubscriptionID, Event: event})
		if err := conn.Write(r.Context(), websocket.MessageText, payload); err == nil {
			_, _, _ = conn.Read(r.Context())
		}
	}))
	defer relay.Close()
	url := "ws" + strings.TrimPrefix(relay.URL, "http")
	signals := nostrSubscribeResponses(ctx, []string{url}, senderKey, key)
	select {
	case signal := <-signals:
		if signal.Phase != message.Phase || signal.author != event.PubKey || signal.Addrs[0] != message.Addrs[0] {
			t.Fatalf("unexpected signal %+v", signal)
		}
	case <-ctx.Done():
		t.Fatal("Nostr response was not delivered")
	}
	cancel()
	select {
	case <-relayClosed:
	case <-time.After(time.Second):
		t.Fatal("stopping left the Nostr WebSocket open")
	}
}

func receiveStatus(t *testing.T, ctx context.Context, statuses <-chan string) string {
	t.Helper()
	select {
	case status := <-statuses:
		return status
	case <-ctx.Done():
		t.Fatal("timed out waiting for reverse status")
		return ""
	}
}

func TestReverseRetriesWhenReceiverIsNotListeningYet(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	reserved, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	address := reserved.Addr().(*net.TCPAddr)
	_ = reserved.Close()
	connected := make(chan bool, 1)
	go func() {
		connected <- connectReverse(ctx, address.String(), func(_ context.Context, conn net.Conn) bool {
			_ = conn.Close()
			return true
		})
	}()
	select {
	case <-connected:
		t.Fatal("sender stopped after the receiver refused the first connection")
	case <-time.After(150 * time.Millisecond):
	}
	listener, err := net.ListenTCP("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	select {
	case ok := <-connected:
		if !ok {
			t.Fatal("sender did not retry after the receiver started listening")
		}
	case <-ctx.Done():
		t.Fatal("receiver never got a retry")
	}
}

func TestStopInterruptsSyncthingHandshake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_ = listener.SetDeadline(time.Now().Add(3 * time.Second))
	cert, _, err := stGenerateCert()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- stRelayJoinLoop(ctx, listener.Addr().String(), cert, make(chan net.Conn), false) }()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The relay accepted TCP and never answers TLS.
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled relay handshake unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("stop waited for the relay's TLS deadline")
	}
}
