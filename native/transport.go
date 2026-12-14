package mobile

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/nbd-wtf/go-nostr"
	"github.com/xtaci/smux"
)

type transferStream struct {
	net.Conn
	lines *bufio.Reader
	stop  func() bool
	mux   *smux.Session
}

func (s *transferStream) Close() error {
	s.stop()
	err := s.Conn.Close()
	if s.mux != nil {
		s.mux.Close()
	}
	return err
}

func finishStream(s *transferStream) {
	_ = s.SetWriteDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(s, "DONE\n")
	_ = s.Close()
}

type receiver struct {
	ctx      context.Context
	sess     session
	token    string
	key      []byte
	hosts    string
	control  string
	observer Observer
}

func (r *receiver) controlMessage(ctx context.Context, phase string, addresses []string) {
	if r.control == "" {
		return
	}
	limited, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = nostrPublishResponse(limited, r.control, r.sess.NostrPubKey, r.key, addresses, phase, false)
}

func (r *receiver) refresh() {
	if r.sess.NostrPubKey == "" {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	msg, err := nostrFetchAddrs(ctx, r.sess.NostrPubKey, r.key, false)
	if err != nil {
		return
	}
	r.sess.AltAddrs = append(r.sess.AltAddrs, msg.Addrs...)
	if r.sess.Relay == "" {
		r.sess.Relay = msg.Relay
	}
	if msg.STDeviceID != "" && len(msg.STRelays) > len(r.sess.STRelays) {
		r.sess.STDeviceID = msg.STDeviceID
		r.sess.STRelays = msg.STRelays
	}
}

// Race authenticated probes, not raw sockets. A winning mux outlives the probe deadline.
func (r receiver) connectPeer(mode string) (*transferStream, string, error) {
	emit(r.observer, event{Phase: "connecting", Route: mode})
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	type result struct {
		stream *transferStream
		route  string
	}
	ready := make(chan result)
	done := make(chan struct{}, 3)
	pending := 0
	submit := func(route string, stream *transferStream) {
		select {
		case ready <- result{stream, route}:
		case <-ctx.Done():
			stream.Close()
		}
	}
	if mode == "auto" {
		for route, dial := range map[string]func(context.Context) (*transferStream, error){"direct": r.direct, "reverse": r.reverse} {
			pending++
			go func() {
				if s, err := dial(ctx); err == nil {
					submit(route, s)
				}
				done <- struct{}{}
			}()
		}
	}
	if r.control != "" {
		pending++
		go func() {
			runPeer(ctx, r.control, r.sess.NostrPubKey, r.key, nil, mode, func(route string, mux *smux.Session) {
				conn, err := mux.OpenStream()
				if err != nil {
					return
				}
				stream, err := r.handshake(ctx, conn, bufio.NewReader(conn))
				if err != nil {
					return
				}
				stream.mux = mux
				submit(route, stream)
				select {
				case <-mux.CloseChan():
				case <-r.ctx.Done():
				}
			})
			done <- struct{}{}
		}()
	}
	for pending > 0 {
		select {
		case win := <-ready:
			return win.stream, win.route, nil
		case <-done:
			pending--
		case <-ctx.Done():
			return nil, mode, ctx.Err()
		}
	}
	return nil, mode, appError("connectionFailed")
}

func (r *receiver) open(route string) (*transferStream, error) {
	emit(r.observer, event{Phase: "connecting", Route: route})
	switch route {
	case "direct":
		return r.direct(r.ctx)
	case "reverse":
		return r.reverse(r.ctx)
	case "litedrop":
		return r.builtinRelay()
	case "syncthing":
		if r.sess.STDeviceID == "" || len(r.sess.STRelays) == 0 {
			return nil, errors.New("нет адреса ретранслятора Syncthing")
		}
		ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
		defer cancel()
		conn, err := stReceiverConnect(ctx, r.sess.STRelays, r.sess.STDeviceID, false)
		if err != nil {
			return nil, err
		}
		return r.handshake(ctx, conn, bufio.NewReader(conn))
	}
	return nil, errors.New("неизвестный режим подключения")
}

func (r *receiver) direct(parent context.Context) (*transferStream, error) {
	addresses := append([]string{r.sess.Addr}, r.sess.AltAddrs...)
	seen := make(map[string]bool)
	ctx, cancel := context.WithTimeout(parent, 7*time.Second)
	defer cancel()
	results := make(chan *transferStream)
	count := 0
	for _, addr := range addresses {
		if !validAddress(addr) || seen[addr] || count >= 24 {
			continue
		}
		seen[addr] = true
		count++
		go func(addr string) {
			dialer := net.Dialer{Timeout: 4 * time.Second}
			var stream *transferStream
			if conn, err := dialer.DialContext(ctx, "tcp", addr); err == nil {
				stream, _ = r.handshake(ctx, conn, bufio.NewReader(conn))
			}
			select {
			case results <- stream:
			case <-ctx.Done():
				if stream != nil {
					_ = stream.Close()
				}
			}
		}(addr)
	}
	for range count {
		select {
		case stream := <-results:
			if stream != nil {
				return stream, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("нет доступного прямого адреса")
}

func (r *receiver) reverse(parent context.Context) (*transferStream, error) {
	if r.control == "" {
		return nil, errors.New("отправитель не указал параметры Nostr")
	}
	ctx, cancel := context.WithTimeout(parent, 18*time.Second)
	defer cancel()
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", ":0")
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	addresses := localAddresses(r.hosts, port)
	if len(addresses) == 0 {
		return nil, errors.New("нет локального адреса для обратного подключения")
	}
	go r.controlMessage(ctx, "reverse_addrs", addresses)
	for ctx.Err() == nil {
		conn, err := listener.Accept()
		if err != nil {
			return nil, err
		}
		probe, cancelProbe := context.WithTimeout(ctx, 5*time.Second)
		stream, err := r.handshake(probe, conn, bufio.NewReader(conn))
		cancelProbe()
		if err == nil {
			return stream, nil
		}
	}
	return nil, ctx.Err()
}

func (r *receiver) builtinRelay() (*transferStream, error) {
	value := r.sess.Relay
	if value == "" {
		value = r.sess.Addr
	}
	value, ok := strings.CutPrefix(value, "relay://")
	address, id, found := strings.Cut(value, "/")
	if !ok || !found || !validAddress(address) || id == "" || len(id) > 128 || strings.ContainsAny(id, " \r\n\t/") {
		return nil, errors.New("нет адреса ретранслятора LiteDrop")
	}
	ctx, cancel := context.WithTimeout(r.ctx, 12*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	reader := bufio.NewReader(conn)
	if _, err = fmt.Fprintf(conn, "CONNECT %s\n", id); err == nil {
		var line string
		line, err = readLine(reader)
		if err == nil && !strings.HasPrefix(line, "OK ") {
			err = errors.New("ретранслятор LiteDrop не нашёл отправителя")
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return r.handshake(ctx, conn, reader)
}

func (r *receiver) handshake(ctx context.Context, conn net.Conn, reader *bufio.Reader) (*transferStream, error) {
	tuneTCP(conn)
	stopHandshake := context.AfterFunc(ctx, func() { _ = conn.Close() })
	stream, err := r.authenticate(conn, reader)
	if err == nil {
		err = stream.requestRange(0, 0)
	}
	if !stopHandshake() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if stream != nil {
			_ = stream.Close()
		} else {
			_ = conn.Close()
		}
		return nil, err
	}
	_ = stream.SetDeadline(time.Time{})
	return stream, nil
}

func (r *receiver) authenticate(conn net.Conn, reader *bufio.Reader) (*transferStream, error) {
	if err := sendTokenLine(conn, r.token); err != nil {
		return nil, err
	}
	secure, err := newSecureConn(conn, reader, r.key, false)
	if err != nil {
		return nil, err
	}
	return &transferStream{Conn: secure, lines: bufio.NewReader(secure), stop: context.AfterFunc(r.ctx, func() { _ = conn.Close() })}, nil
}

func (s *transferStream) requestRange(offset, length int64) error {
	if err := s.command(fmt.Sprintf("RANGE %d %d\n", offset, length)); err != nil {
		return err
	}
	line, err := readLine(s.lines)
	if err == nil && line != "OK" {
		err = appError("rangeRejected")
	}
	return err
}

func (s *transferStream) command(value string) error {
	_ = s.SetWriteDeadline(time.Now().Add(15 * time.Second))
	_, err := io.WriteString(s, value)
	return err
}

func readLine(reader *bufio.Reader) (string, error) {
	data, err := reader.ReadSlice('\n')
	return strings.TrimSpace(string(data)), err
}

func validAddress(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" || len(host) > 253 || strings.ContainsAny(host, " \r\n\t/") {
		return false
	}
	_, err = portNumber(port)
	return err == nil
}

func localAddresses(hosts, port string) []string {
	hostsList := strings.Fields(hosts)
	if interfaces, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range interfaces {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.To4() != nil {
				hostsList = append(hostsList, ip.String())
			}
		}
	}
	var result []string
	seen := make(map[string]bool)
	for _, host := range hostsList {
		ip := net.ParseIP(host)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || seen[host] {
			continue
		}
		seen[host] = true
		result = append(result, net.JoinHostPort(host, port))
	}
	return result
}

func newReceiver(ctx context.Context, sess session, token string, key []byte, hosts string, observer Observer) *receiver {
	var control string
	if sess.NostrPubKey != "" {
		control = nostr.GeneratePrivateKey()
	}
	return &receiver{ctx, sess, token, key, hosts, control, observer}
}
