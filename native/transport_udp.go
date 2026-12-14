package mobile

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v3"
	kcp "github.com/xtaci/kcp-go/v5"
	"github.com/xtaci/smux"
)

// ICE already preserves datagram boundaries. Authenticate KCP's control
// packets as well as data, with separate keys for each direction and attempt.
type icePackets struct {
	net.Conn
	peer   net.Addr
	tx, rx *[32]byte
}

func packetMAC(key *[32]byte, b []byte) []byte {
	h := hmac.New(sha256.New, key[:])
	h.Write(b)
	return h.Sum(nil)[:16]
}

func (p *icePackets) WriteTo(b []byte, _ net.Addr) (int, error) {
	frame := make([]byte, len(b)+16)
	copy(frame, b)
	copy(frame[len(b):], packetMAC(p.tx, b))
	_, err := p.Write(frame)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

func (p *icePackets) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, err := p.Read(b)
		if err != nil {
			return 0, nil, err
		}
		if n > 16 && hmac.Equal(b[n-16:n], packetMAC(p.rx, b[:n-16])) {
			return n - 16, p.peer, nil
		}
	}
}

func udpMux(c net.Conn, key []byte, clientID, serverID string, server bool) (*smux.Session, error) {
	id := clientID + ":" + serverID
	tx, err := deriveKey(key, []byte("kcp-c2s:"+id))
	if err != nil {
		return nil, err
	}
	rx, err := deriveKey(key, []byte("kcp-s2c:"+id))
	if err != nil {
		return nil, err
	}
	if server {
		tx, rx = rx, tx
	}
	p := &icePackets{c, c.RemoteAddr(), tx, rx}
	if p.peer == nil {
		return nil, net.ErrClosed
	}
	s, err := kcp.NewConn4(1, p.peer, nil, 0, 0, true, p)
	if err != nil {
		return nil, err
	}
	s.SetMtu(1200)
	s.SetStreamMode(true)
	s.SetWindowSize(512, 512)
	// kcp-go grows its congestion window per incoming ACK datagram. Batching
	// ACKs for a whole burst throttles that growth on high-latency links.
	s.SetACKNoDelay(true)
	// Use the normal 100 ms RTO floor and allow for mobile RTT jitter.
	// ACKs and window advances still flush immediately.
	s.SetNoDelay(0, 60, 2, 0)
	start := smux.Client
	if server {
		start = smux.Server
	}
	m, err := start(s, nil)
	if err != nil {
		s.Close()
		return nil, err
	}
	return m, nil
}

func gatherICE(ctx context.Context, a *ice.Agent) (*iceSignal, error) {
	done := make(chan struct{})
	if err := a.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(done)
		}
	}); err != nil {
		return nil, err
	}
	if err := a.GatherCandidates(); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-done:
	}
	u, p, err := a.GetLocalUserCredentials()
	if err != nil {
		return nil, err
	}
	list, err := a.GetLocalCandidates()
	if err != nil {
		return nil, err
	}
	s := &iceSignal{User: u, Password: p}
	for _, c := range list {
		s.Candidates = append(s.Candidates, c.Marshal())
	}
	return s, nil
}

func connectICE(ctx context.Context, a *ice.Agent, remote *iceSignal, server bool) (*ice.Conn, error) {
	if remote.User == "" || remote.Password == "" || len(remote.Candidates) > 64 {
		return nil, fmt.Errorf("invalid ICE credentials or candidate count")
	}
	valid := 0
	for _, raw := range remote.Candidates {
		c, err := ice.UnmarshalCandidate(raw)
		if err != nil || !c.NetworkType().IsUDP() || !net.ParseIP(c.Address()).IsGlobalUnicast() || c.Port() < 1 || c.Port() > 65535 {
			continue
		}
		if err := a.AddRemoteCandidate(c); err != nil {
			return nil, err
		}
		valid++
	}
	if valid == 0 {
		return nil, fmt.Errorf("no usable peer candidates")
	}
	if server {
		return a.Accept(ctx, remote.User, remote.Password)
	}
	return a.Dial(ctx, remote.User, remote.Password)
}

// The receiver offers, the sender answers. Only setup has a time limit;
// successful sessions live until the transfer ends or keepalives fail.
func runPeer(parent context.Context, sk, peer string, key []byte, offer *iceSignal, mode string, handle func(string, *smux.Session)) error {
	var workers sync.WaitGroup
	defer workers.Wait()
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	server := offer != nil
	var responses <-chan reverseSignal
	if !server {
		responses = nostrSubscribeResponses(ctx, defaultNostrRelays, sk, key)
	}
	wait := 2500 * time.Millisecond
	cfg := ice.AgentConfig{
		NetworkTypes:      []ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6},
		CandidateTypes:    []ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive},
		STUNGatherTimeout: &wait,
	}
	for _, url := range []string{"stun:stun.cloudflare.com:3478", "stun:stun.l.google.com:19302"} {
		u, err := stun.ParseURI(url)
		if err != nil {
			return err
		}
		cfg.Urls = append(cfg.Urls, u)
	}
	a, err := ice.NewAgent(&cfg)
	if err != nil {
		return err
	}
	defer a.Close()
	// Gather both transports in parallel and share the encrypted Nostr
	// round trip. Old peers ignore the extra field and use ICE as before.
	tcp := make(chan *tcpMapping)
	go func() {
		var mapping *tcpMapping
		if mode != "ice" && (!server || offer.TCP != "") {
			mapping = gatherTCP(ctx)
		}
		select {
		case tcp <- mapping:
		case <-ctx.Done():
			if mapping != nil {
				mapping.Close()
			}
		}
	}()
	local, err := gatherICE(ctx, a)
	if err != nil {
		return err
	}
	var mapping *tcpMapping
	select {
	case mapping = <-tcp:
	case <-ctx.Done():
		return ctx.Err()
	}
	if mapping != nil {
		local.TCP = mapping.addr
		defer func() {
			if mapping != nil {
				mapping.Close()
			}
		}()
	}
	if len(local.Candidates) == 0 && mapping == nil {
		return fmt.Errorf("no local candidates")
	}
	if mode == "punch" {
		if mapping == nil {
			return fmt.Errorf("no TCP mapping")
		}
		local.Candidates = nil
	}
	phase := "ice_offer"
	if server {
		phase = "ice_answer"
	}
	if err := publishSignal(ctx, sk, peer, key, nostrSignalMsg{Phase: phase, ICE: local}, false); err != nil {
		return err
	}
	for offer == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-responses:
			if !ok {
				return fmt.Errorf("ICE signaling closed")
			}
			if msg.author == peer && msg.Phase == "ice_answer" {
				offer = msg.ICE
			}
		}
	}
	if offer.User == "" || offer.Password == "" || len(offer.Candidates) > 64 {
		return fmt.Errorf("invalid peer signal")
	}
	if mapping != nil && offer.TCP != "" {
		mp := mapping
		workers.Go(func() {
			m, err := punchTCP(parent, mp, local, offer, key, server)
			if err != nil {
				return
			}
			defer m.Close()
			handle("punch", m)
		})
		mapping = nil
	} else if mapping != nil {
		mapping.Close()
		mapping = nil
	}
	if mode == "punch" {
		return nil
	}
	c, err := connectICE(ctx, a, offer, server)
	if err != nil {
		return err
	}
	cancel()
	clientID, serverID := local.User, offer.User
	if server {
		clientID, serverID = serverID, clientID
	}
	m, err := udpMux(c, key, clientID, serverID, server)
	if err != nil {
		return err
	}
	defer m.Close()
	handle("ice", m)
	return nil
}
