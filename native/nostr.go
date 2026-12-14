package mobile

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
	"golang.org/x/crypto/nacl/secretbox"
)

// nostrEventKind is the Nostr event kind used for signaling.
// 30078 = Application-Specific Data (addressable, replaceable by author+d-tag).
const nostrEventKind = 30078

var defaultNostrRelays = []string{
	"wss://relay.damus.io",
	"wss://nos.lol",
	"wss://relay.primal.net",
	"wss://relay.nostr.band",
	"wss://nostr.mom",
	"wss://offchain.pub",
	"wss://nostr-pub.wellorder.net",
	"wss://relay.snort.social",
}

func init() {
	// Suppress go-nostr library logs by default.
	nostr.InfoLogger = log.New(io.Discard, "", 0)
	nostr.DebugLogger = log.New(io.Discard, "", 0)
}

// nostrSignalMsg is the encrypted content of a Nostr signaling event.
type nostrSignalMsg struct {
	ICE        *iceSignal `json:"ice,omitempty"`
	Addrs      []string   `json:"addrs,omitempty"`
	Relay      string     `json:"relay,omitempty"`
	STDeviceID string     `json:"st_id,omitempty"`
	STRelays   []string   `json:"st_relays,omitempty"`
	Phase      string     `json:"phase,omitempty"`
}

type iceSignal struct {
	TCP        string `json:"tcp,omitempty"`
	User       string
	Password   string
	Candidates []string
}

type nostrShortTokenMsg struct {
	Token string `json:"token"`
}

// sessionTag derives a short hex lookup tag from the session key.
func sessionTag(sessionKey []byte) string {
	h := sha256.Sum256(sessionKey)
	return hex.EncodeToString(h[:8]) // 16 hex chars
}

// nostrEncrypt encrypts plaintext with sessionKey using NaCl secretbox.
// Returns base64-encoded nonce+ciphertext.
func nostrEncrypt(sessionKey []byte, plaintext []byte) (string, error) {
	encKey, err := deriveKey(sessionKey, []byte("mitsync-nostr-v1"))
	if err != nil {
		return "", err
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	sealed := secretbox.Seal(nonce[:], plaintext, &nonce, encKey)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// nostrDecrypt decrypts base64-encoded nonce+ciphertext with sessionKey.
func nostrDecrypt(sessionKey []byte, ciphertext string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return nil, err
	}
	if len(data) < 24+secretbox.Overhead {
		return nil, fmt.Errorf("ciphertext too short")
	}
	encKey, err := deriveKey(sessionKey, []byte("mitsync-nostr-v1"))
	if err != nil {
		return nil, err
	}
	var nonce [24]byte
	copy(nonce[:], data[:24])
	plain, ok := secretbox.Open(nil, data[24:], &nonce, encKey)
	if !ok {
		return nil, fmt.Errorf("nostr content decryption failed")
	}
	return plain, nil
}

// nostrPublish sends ev to relays, returning how many accepted it. It stops
// early once minOK relays accept (redundancy without waiting on slow relays),
// but otherwise waits up to the timeout for as many as it can. Publishing to
// several relays lets the peer still find the event if some relays are
// unreachable from its network.
func nostrPublish(ctx context.Context, relays []string, ev nostr.Event, minOK int, debug bool) int {
	pubCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	results := make(chan bool, len(relays))
	for _, url := range relays {
		go func() {
			relayCtx, disconnect := context.WithCancel(pubCtx)
			defer disconnect()
			relay := nostr.NewRelay(relayCtx, url)
			err := relay.Connect(relayCtx)
			if err == nil {
				err = relay.Publish(relayCtx, ev)
			}
			if debug && err != nil {
				log.Printf("[nostr] publish to %s failed: %v", url, err)
			}
			results <- err == nil
		}()
	}
	published := 0
	for range relays {
		select {
		case <-pubCtx.Done():
			return published
		case ok := <-results:
			if ok {
				published++
				if published >= max(minOK, 1) {
					return published
				}
			}
		}
	}
	return published
}

// nostrPublishAddrs publishes sender's connection addresses to Nostr relays.
// Runs synchronously; caller should wrap in a goroutine for background use.
func nostrPublishAddrs(ctx context.Context, sk string, sessionKey []byte, addrs []string, relay string, stDeviceID string, stRelays []string, debug bool) error {
	msg := nostrSignalMsg{Addrs: addrs, Relay: relay, STDeviceID: stDeviceID, STRelays: stRelays}
	data, _ := json.Marshal(msg)
	content, err := nostrEncrypt(sessionKey, data)
	if err != nil {
		return err
	}

	tag := sessionTag(sessionKey)
	pk, _ := nostr.GetPublicKey(sk)
	expiration := fmt.Sprintf("%d", time.Now().Add(1*time.Hour).Unix())

	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      nostrEventKind,
		Tags: nostr.Tags{
			nostr.Tag{"d", tag},
			nostr.Tag{"expiration", expiration},
		},
		Content: content,
	}
	if err := ev.Sign(sk); err != nil {
		return fmt.Errorf("sign event: %w", err)
	}

	if n := nostrPublish(ctx, defaultNostrRelays, ev, 2, debug); n == 0 {
		return fmt.Errorf("failed to publish to any Nostr relay")
	} else if debug {
		log.Printf("[nostr] published addresses to %d relay(s)", n)
	}
	return nil
}

// nostrFetchAddrs fetches sender's addresses from Nostr relays.
func nostrFetchAddrs(ctx context.Context, senderPubKey string, sessionKey []byte, debug bool) (*nostrSignalMsg, error) {
	tag := sessionTag(sessionKey)

	pool := nostr.NewSimplePool(ctx)

	filter := nostr.Filter{
		Kinds:   []int{nostrEventKind},
		Authors: []string{senderPubKey},
		Tags:    nostr.TagMap{"d": []string{tag}},
		Limit:   1,
	}

	re := pool.QuerySingle(ctx, defaultNostrRelays, filter)
	if re == nil || re.Event == nil {
		return nil, fmt.Errorf("no Nostr event found for sender %s", senderPubKey[:16])
	}

	if debug {
		log.Printf("[nostr] fetched event %s from %s", re.Event.ID[:8], re.Relay.URL)
	}

	plain, err := nostrDecrypt(sessionKey, re.Event.Content)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w", err)
	}

	var msg nostrSignalMsg
	if err := json.Unmarshal(plain, &msg); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}

	return &msg, nil
}

// nostrPublishResponse publishes receiver's listen addresses as a response event.
func nostrPublishResponse(ctx context.Context, sk string, senderPubKey string, sessionKey []byte, addrs []string, phase string, debug bool) error {
	msg := nostrSignalMsg{Addrs: addrs, Phase: strings.TrimSpace(phase)}
	return publishSignal(ctx, sk, senderPubKey, sessionKey, msg, debug)
}

func publishSignal(ctx context.Context, sk, senderPubKey string, sessionKey []byte, msg nostrSignalMsg, debug bool) error {
	data, _ := json.Marshal(msg)
	content, err := nostrEncrypt(sessionKey, data)
	if err != nil {
		return err
	}

	tag := sessionTag(sessionKey) + "-resp"
	if msg.ICE != nil {
		// Addressable ICE events must not replace reverse TCP announcements.
		tag = sessionTag(sessionKey) + "-ice-" + senderPubKey
	}
	pk, _ := nostr.GetPublicKey(sk)
	expiration := fmt.Sprintf("%d", time.Now().Add(1*time.Hour).Unix())

	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      nostrEventKind,
		Tags: nostr.Tags{
			nostr.Tag{"d", tag},
			nostr.Tag{"p", senderPubKey},
			nostr.Tag{"expiration", expiration},
		},
		Content: content,
	}
	if err := ev.Sign(sk); err != nil {
		return fmt.Errorf("sign response: %w", err)
	}

	if nostrPublish(ctx, defaultNostrRelays, ev, 2, debug) == 0 {
		return fmt.Errorf("failed to publish response to any Nostr relay")
	}
	return nil
}

func nostrSubscribeResponses(ctx context.Context, relays []string, sk string, sessionKey []byte) <-chan reverseSignal {
	ch := make(chan reverseSignal, 10)
	tag := sessionTag(sessionKey)
	pk, _ := nostr.GetPublicKey(sk)
	filter := nostr.Filter{
		Kinds: []int{nostrEventKind},
		Tags:  nostr.TagMap{"d": {tag + "-resp", tag + "-ice-" + pk}, "p": {pk}},
	}
	var workers sync.WaitGroup
	for _, url := range relays {
		workers.Go(func() {
			for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, 8*time.Second) {
				readRelayResponses(ctx, url, filter, sessionKey, ch)
				if !waitContext(ctx, delay) {
					return
				}
			}
		})
	}
	go func() {
		workers.Wait()
		close(ch)
	}()
	return ch
}

func readRelayResponses(ctx context.Context, url string, filter nostr.Filter, sessionKey []byte, out chan<- reverseSignal) {
	connect, cancel := context.WithTimeout(ctx, 7*time.Second)
	conn, _, err := websocket.Dial(connect, url, nil)
	cancel()
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	const subID = "litedrop-responses"
	request := nostr.ReqEnvelope{SubscriptionID: subID, Filters: nostr.Filters{filter}}
	data, err := request.MarshalJSON()
	if err != nil {
		return
	}
	write, cancelWrite := context.WithTimeout(ctx, 5*time.Second)
	err = conn.Write(write, websocket.MessageText, data)
	cancelWrite()
	if err != nil {
		return
	}
	listening, stopListening := context.WithCancel(ctx)
	defer stopListening()
	go func() {
		ticker := time.NewTicker(25 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-listening.Done():
				return
			case <-ticker.C:
				ping, cancel := context.WithTimeout(listening, 5*time.Second)
				err := conn.Ping(ping)
				cancel()
				if err != nil {
					stopListening()
					return
				}
			}
		}
	}()
	for listening.Err() == nil {
		_, body, err := conn.Read(listening)
		if err != nil {
			return
		}
		envelope := nostr.ParseMessage(string(body))
		if closed, ok := envelope.(*nostr.ClosedEnvelope); ok && closed.SubscriptionID == subID {
			return
		}
		event, ok := envelope.(*nostr.EventEnvelope)
		if !ok || event.SubscriptionID == nil || *event.SubscriptionID != subID || !filter.Matches(&event.Event) || !event.CheckID() {
			continue
		}
		if ok, _ := event.CheckSignature(); !ok {
			continue
		}
		plain, err := nostrDecrypt(sessionKey, event.Content)
		if err != nil {
			continue
		}
		var msg nostrSignalMsg
		if err := json.Unmarshal(plain, &msg); err != nil {
			continue
		}
		select {
		case out <- reverseSignal{nostrSignalMsg: msg, author: event.PubKey, id: event.ID, createdAt: int64(event.CreatedAt)}:
		case <-listening.Done():
			return
		}
	}
}

// nostrPublishShortToken publishes an encrypted long token under a short lookup ID.
func nostrPublishShortToken(ctx context.Context, sk string, shortID string, shortKey []byte, longToken string, debug bool) error {
	msg := nostrShortTokenMsg{Token: longToken}
	data, _ := json.Marshal(msg)
	content, err := nostrEncrypt(shortKey, data)
	if err != nil {
		return err
	}

	pk, _ := nostr.GetPublicKey(sk)
	expiration := fmt.Sprintf("%d", time.Now().Add(1*time.Hour).Unix())

	ev := nostr.Event{
		PubKey:    pk,
		CreatedAt: nostr.Now(),
		Kind:      nostrEventKind,
		Tags: nostr.Tags{
			nostr.Tag{"d", shortID},
			nostr.Tag{"t", "litedrop-short-v2"},
			nostr.Tag{"expiration", expiration},
		},
		Content: content,
	}
	if err := ev.Sign(sk); err != nil {
		return fmt.Errorf("sign short token event: %w", err)
	}

	// Publish to several relays for redundancy so the receiver can resolve the
	// short token even if some relays are unreachable from its network.
	if nostrPublish(ctx, defaultNostrRelays, ev, 3, debug) == 0 {
		return fmt.Errorf("failed to publish short token to any Nostr relay")
	}
	return nil
}

// nostrResolveShortToken resolves a short ID into a long token using Nostr relays.
func nostrResolveShortToken(ctx context.Context, shortID string, shortKey []byte, debug bool) (string, error) {
	pool := nostr.NewSimplePool(ctx)

	filter := nostr.Filter{
		Kinds: []int{nostrEventKind},
		Tags: nostr.TagMap{
			"d": []string{shortID},
			"t": []string{"litedrop-short-v2"},
		},
		Limit: 1,
	}

	re := pool.QuerySingle(ctx, defaultNostrRelays, filter)
	if re == nil || re.Event == nil {
		return "", fmt.Errorf("short token not found")
	}

	if debug {
		log.Printf("[nostr] fetched short token event %s from %s", re.Event.ID[:8], re.Relay.URL)
	}

	plain, err := nostrDecrypt(shortKey, re.Event.Content)
	if err != nil {
		return "", fmt.Errorf("decrypt short token: %w", err)
	}

	var msg nostrShortTokenMsg
	if err := json.Unmarshal(plain, &msg); err != nil {
		return "", fmt.Errorf("unmarshal short token: %w", err)
	}
	if strings.TrimSpace(msg.Token) == "" {
		return "", fmt.Errorf("short token payload is empty")
	}
	return strings.TrimSpace(msg.Token), nil
}
