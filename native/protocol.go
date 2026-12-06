package mobile

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/scrypt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

func createToken(sess session) (string, []byte, error) {
	sessionKey := make([]byte, sessionKeyLen)
	if _, err := rand.Read(sessionKey); err != nil {
		return "", nil, err
	}
	payload, err := encodeSessionBinary(sess)
	if err != nil {
		return "", nil, err
	}
	encKey, err := deriveKey(sessionKey, []byte("mitsync-token-v2"))
	if err != nil {
		return "", nil, err
	}
	var nonce [tokenNonceLen]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", nil, err
	}
	sealed := secretbox.Seal(nil, payload, &nonce, encKey)
	buf := make([]byte, 0, 1+sessionKeyLen+tokenNonceLen+len(sealed))
	buf = append(buf, tokenVersion)
	buf = append(buf, sessionKey...)
	buf = append(buf, nonce[:]...)
	buf = append(buf, sealed...)
	return base64.RawURLEncoding.EncodeToString(buf), sessionKey, nil
}

func parseToken(token string) (session, []byte, error) {
	var sess session
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return sess, nil, err
	}
	minLen := 1 + sessionKeyLen + tokenNonceLen + secretbox.Overhead
	if len(raw) < minLen {
		return sess, nil, errors.New("token too short")
	}
	if raw[0] != tokenVersion {
		return sess, nil, fmt.Errorf("unsupported token version: %d", raw[0])
	}
	sessionKey := raw[1 : 1+sessionKeyLen]
	var nonce [tokenNonceLen]byte
	copy(nonce[:], raw[1+sessionKeyLen:1+sessionKeyLen+tokenNonceLen])
	ciphertext := raw[1+sessionKeyLen+tokenNonceLen:]
	encKey, err := deriveKey(sessionKey, []byte("mitsync-token-v2"))
	if err != nil {
		return sess, nil, err
	}
	plain, ok := secretbox.Open(nil, ciphertext, &nonce, encKey)
	if !ok {
		return sess, nil, errors.New("token decryption failed")
	}
	sess, err = decodeSessionBinary(plain)
	if err != nil {
		return sess, nil, err
	}
	return sess, append([]byte(nil), sessionKey...), nil
}

func parseShortToken(token string) (shortID string, shortKey []byte, err error) {
	compact := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(token), "-", ""))
	if len(compact) != shortTokenGroupSize*shortTokenGroups {
		return "", nil, fmt.Errorf("invalid short token length")
	}
	for _, ch := range compact {
		if !shortTokenCharAllowed(ch) {
			return "", nil, fmt.Errorf("short token contains unsupported characters")
		}
	}
	idPart := compact[:shortTokenIDChars]
	keyPart := compact[shortTokenIDChars:]
	return idPart, shortTokenKey(idPart, keyPart), nil
}

// shortTokenKey stretches the ~47-bit short-token key with scrypt. The Nostr
// event holding the long token is public (findable by its ID tag), so a fast
// KDF would let anyone brute-force it offline within its 1h lifetime.
func shortTokenKey(id, keyPart string) []byte {
	k, err := scrypt.Key([]byte("shortkey:"+keyPart), []byte("litedrop-short-v2:"+id), 1<<15, 8, 1, 32)
	if err != nil {
		panic(err) // only on invalid constant parameters
	}
	return k
}

func looksLikeShortToken(token string) bool {
	compact := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(token), "-", ""))
	if len(compact) != shortTokenGroupSize*shortTokenGroups {
		return false
	}
	for _, ch := range compact {
		if !shortTokenCharAllowed(ch) {
			return false
		}
	}
	return true
}

func parseAnyToken(parent context.Context, token string, debug bool) (session, []byte, string, error) {
	token = strings.TrimSpace(token)
	if looksLikeShortToken(token) {
		shortID, shortKey, err := parseShortToken(token)
		if err != nil {
			return session{}, nil, "", err
		}
		ctx, cancel := context.WithTimeout(parent, 12*time.Second)
		longToken, err := nostrResolveShortToken(ctx, shortID, shortKey, debug)
		cancel()
		if err != nil {
			return session{}, nil, "", fmt.Errorf("short token lookup failed: %w", err)
		}
		sess, sessionKey, err := parseToken(longToken)
		if err != nil {
			return session{}, nil, "", fmt.Errorf("resolved token is invalid: %w", err)
		}
		return sess, sessionKey, longToken, nil
	}
	sess, sessionKey, err := parseToken(token)
	if err != nil {
		return session{}, nil, "", err
	}
	return sess, sessionKey, token, nil
}

func randomShortTokenChars(n int) (string, error) {
	if n <= 0 {
		return "", fmt.Errorf("invalid short token length")
	}
	b := make([]byte, n)
	rb := make([]byte, n)
	if _, err := rand.Read(rb); err != nil {
		return "", err
	}
	for i := 0; i < n; i++ {
		if int(rb[i]%100) < shortTokenDigitPct {
			b[i] = shortTokenDigits[int(rb[i])%len(shortTokenDigits)]
		} else {
			b[i] = shortTokenLetters[int(rb[i])%len(shortTokenLetters)]
		}
	}
	return string(b), nil
}

func shortTokenCharAllowed(ch rune) bool {
	return strings.ContainsRune(shortTokenDigits, ch) || strings.ContainsRune(shortTokenLetters, ch)
}

func groupToken(s string, group int) string {
	if group <= 0 || len(s) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s) + len(s)/group)
	for i, ch := range s {
		if i > 0 && i%group == 0 {
			out.WriteByte('-')
		}
		out.WriteRune(ch)
	}
	return out.String()
}

func encodeSessionBinary(sess session) ([]byte, error) {
	var buf bytes.Buffer
	sha, err := hex.DecodeString(sess.File.SHA256)
	if err != nil || len(sha) != 32 {
		return nil, fmt.Errorf("invalid sha256 hex: %s", sess.File.SHA256)
	}
	buf.Write(sha)
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], uint64(sess.File.Size))
	buf.Write(tmp[:])
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(sess.Ts))
	buf.Write(ts[:])
	allAddrs := append([]string{sess.Addr}, sess.AltAddrs...)
	if len(allAddrs) > 255 {
		allAddrs = allAddrs[:255]
	}
	buf.WriteByte(byte(len(allAddrs)))
	for _, addr := range allAddrs {
		if len(addr) > 255 {
			addr = addr[:255]
		}
		buf.WriteByte(byte(len(addr)))
		buf.WriteString(addr)
	}
	var rl [2]byte
	binary.BigEndian.PutUint16(rl[:], uint16(len(sess.Relay)))
	buf.Write(rl[:])
	buf.WriteString(sess.Relay)
	name := sess.File.Name
	if len(name) > 255 {
		name = name[:255]
	}
	buf.WriteByte(byte(len(name)))
	buf.WriteString(name)
	if sess.NostrPubKey != "" {
		npk, err := hex.DecodeString(sess.NostrPubKey)
		if err == nil && len(npk) == 32 {
			buf.WriteByte(32)
			buf.Write(npk)
		}
	}
	if sess.File.IsDir {
		buf.WriteByte(0xBB)
	}
	if sess.STDeviceID != "" {
		stID, err := hex.DecodeString(sess.STDeviceID)
		if err == nil && len(stID) == 32 {
			buf.WriteByte(0xAA)
			buf.Write(stID)
			count := len(sess.STRelays)
			if count > 255 {
				count = 255
			}
			buf.WriteByte(byte(count))
			for _, r := range sess.STRelays[:count] {
				if len(r) > 255 {
					r = r[:255]
				}
				buf.WriteByte(byte(len(r)))
				buf.WriteString(r)
			}
		}
	}
	return buf.Bytes(), nil
}

func decodeSessionBinary(data []byte) (session, error) {
	var sess session
	if len(data) < 32+8+8+1 {
		return sess, errors.New("binary payload too short")
	}
	r := bytes.NewReader(data)
	sha := make([]byte, 32)
	if _, err := io.ReadFull(r, sha); err != nil {
		return sess, err
	}
	sess.File.SHA256 = hex.EncodeToString(sha)
	var sizeBuf [8]byte
	if _, err := io.ReadFull(r, sizeBuf[:]); err != nil {
		return sess, err
	}
	sess.File.Size = int64(binary.BigEndian.Uint64(sizeBuf[:]))
	var tsBuf [8]byte
	if _, err := io.ReadFull(r, tsBuf[:]); err != nil {
		return sess, err
	}
	sess.Ts = int64(binary.BigEndian.Uint64(tsBuf[:]))
	countByte, err := r.ReadByte()
	if err != nil {
		return sess, err
	}
	count := int(countByte)
	for i := 0; i < count; i++ {
		lenByte, err := r.ReadByte()
		if err != nil {
			return sess, err
		}
		addrBuf := make([]byte, int(lenByte))
		if _, err := io.ReadFull(r, addrBuf); err != nil {
			return sess, err
		}
		if i == 0 {
			sess.Addr = string(addrBuf)
		} else {
			sess.AltAddrs = append(sess.AltAddrs, string(addrBuf))
		}
	}
	var rlBuf [2]byte
	if _, err := io.ReadFull(r, rlBuf[:]); err != nil {
		return sess, err
	}
	relayLen := int(binary.BigEndian.Uint16(rlBuf[:]))
	if relayLen > 0 {
		relayBuf := make([]byte, relayLen)
		if _, err := io.ReadFull(r, relayBuf); err != nil {
			return sess, err
		}
		sess.Relay = string(relayBuf)
	}
	nameLenByte, err := r.ReadByte()
	if err != nil {
		return sess, err
	}
	nameBuf := make([]byte, int(nameLenByte))
	if _, err := io.ReadFull(r, nameBuf); err != nil {
		return sess, err
	}
	sess.File.Name = string(nameBuf)
	if r.Len() > 0 {
		npkLen, _ := r.ReadByte()
		if npkLen == 32 {
			npk := make([]byte, 32)
			if _, err := io.ReadFull(r, npk); err != nil {
				return sess, err
			}
			sess.NostrPubKey = hex.EncodeToString(npk)
		} else {
			_ = r.UnreadByte()
		}
	}
	for r.Len() > 0 {
		marker, err := r.ReadByte()
		if err != nil {
			break
		}
		if marker == 0xBB {
			sess.File.IsDir = true
			continue
		}
		if marker == 0xAA {
			stID := make([]byte, 32)
			if _, err := io.ReadFull(r, stID); err == nil {
				sess.STDeviceID = hex.EncodeToString(stID)
				if r.Len() > 0 {
					relayCount, _ := r.ReadByte()
					for i := 0; i < int(relayCount) && r.Len() > 0; i++ {
						rLen, _ := r.ReadByte()
						rBuf := make([]byte, int(rLen))
						if _, err := io.ReadFull(r, rBuf); err == nil {
							sess.STRelays = append(sess.STRelays, string(rBuf))
						}
					}
				}
			}
		}
	}
	return sess, nil
}

func deriveKey(secret, info []byte) (*[32]byte, error) {
	var key [32]byte
	reader := hkdf.New(sha256.New, secret, nil, info)
	if _, err := io.ReadFull(reader, key[:]); err != nil {
		return nil, err
	}
	return &key, nil
}

type secureConn struct {
	conn      net.Conn
	rawReader io.Reader
	writeKey  [32]byte
	readKey   [32]byte
	writeMu   sync.Mutex
	readMu    sync.Mutex
	writeSeq  uint64
	readSeq   uint64
	readBuf   []byte
	writeBuf  []byte
	sealedBuf []byte
}

const maxFramePayload = 512 << 10

func newSecureConn(conn net.Conn, rawReader io.Reader, sessionKey []byte, isServer bool) (*secureConn, error) {
	// Per-connection random salt mixed into key derivation. Without it every
	// connection of a session (parallel workers, reconnects) would encrypt with
	// the same keys and the same counter nonces starting at 0 — catastrophic
	// keystream reuse for XSalsa20-Poly1305, observable by e.g. a relay operator.
	// The client (the side that sent the token) generates and sends the salt.
	var salt [16]byte
	if isServer {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		if _, err := io.ReadFull(rawReader, salt[:]); err != nil {
			return nil, fmt.Errorf("read conn salt: %w", err)
		}
		_ = conn.SetReadDeadline(time.Time{})
	} else {
		if _, err := rand.Read(salt[:]); err != nil {
			return nil, err
		}
		if _, err := conn.Write(salt[:]); err != nil {
			return nil, fmt.Errorf("send conn salt: %w", err)
		}
	}
	s2cKey, err := deriveKey(sessionKey, append([]byte("mitsync-s2c-v2:"), salt[:]...))
	if err != nil {
		return nil, err
	}
	c2sKey, err := deriveKey(sessionKey, append([]byte("mitsync-c2s-v2:"), salt[:]...))
	if err != nil {
		return nil, err
	}
	sc := &secureConn{conn: conn, rawReader: rawReader}
	if isServer {
		sc.writeKey = *s2cKey
		sc.readKey = *c2sKey
	} else {
		sc.writeKey = *c2sKey
		sc.readKey = *s2cKey
	}
	return sc, nil
}

func (sc *secureConn) makeNonce(seq uint64) [24]byte {
	var nonce [24]byte
	binary.LittleEndian.PutUint64(nonce[:8], seq)
	return nonce
}

func (sc *secureConn) Write(p []byte) (int, error) {
	sc.writeMu.Lock()
	defer sc.writeMu.Unlock()
	totalWritten := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxFramePayload {
			chunk = p[:maxFramePayload]
		}
		p = p[len(chunk):]
		nonce := sc.makeNonce(sc.writeSeq)
		sc.writeSeq++
		sealed := secretbox.Seal(nil, chunk, &nonce, &sc.writeKey)
		totalLen := 4 + len(sealed)
		if cap(sc.writeBuf) < totalLen {
			sc.writeBuf = make([]byte, totalLen)
		}
		buf := sc.writeBuf[:totalLen]
		binary.BigEndian.PutUint32(buf[:4], uint32(len(sealed)))
		copy(buf[4:], sealed)
		if _, err := sc.conn.Write(buf); err != nil {
			return totalWritten, err
		}
		totalWritten += len(chunk)
	}
	return totalWritten, nil
}

func (sc *secureConn) Read(p []byte) (int, error) {
	sc.readMu.Lock()
	defer sc.readMu.Unlock()
	if len(sc.readBuf) > 0 {
		n := copy(p, sc.readBuf)
		sc.readBuf = sc.readBuf[n:]
		return n, nil
	}
	// Give the peer enough time to send the first encrypted frame.
	// Reverse mode may keep authenticated sockets open for a while
	// before the receiver starts issuing RANGE commands.
	sc.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	var hdr [4]byte
	if _, err := io.ReadFull(sc.rawReader, hdr[:]); err != nil {
		return 0, err
	}
	frameLen := binary.BigEndian.Uint32(hdr[:])
	if frameLen > uint32(maxFramePayload+secretbox.Overhead) {
		return 0, errors.New("encrypted frame too large")
	}
	payloadTimeout := 10*time.Second + time.Duration(frameLen/(30*1024))*time.Second
	sc.conn.SetReadDeadline(time.Now().Add(payloadTimeout))
	if int(frameLen) > cap(sc.sealedBuf) {
		sc.sealedBuf = make([]byte, frameLen)
	}
	sealed := sc.sealedBuf[:frameLen]
	if _, err := io.ReadFull(sc.rawReader, sealed); err != nil {
		return 0, err
	}
	nonce := sc.makeNonce(sc.readSeq)
	sc.readSeq++
	plain, ok := secretbox.Open(nil, sealed, &nonce, &sc.readKey)
	if !ok {
		return 0, errors.New("frame decryption failed")
	}
	n := copy(p, plain)
	if n < len(plain) {
		sc.readBuf = plain[n:]
	}
	return n, nil
}

func (sc *secureConn) Close() error                       { return sc.conn.Close() }
func (sc *secureConn) LocalAddr() net.Addr                { return sc.conn.LocalAddr() }
func (sc *secureConn) RemoteAddr() net.Addr               { return sc.conn.RemoteAddr() }
func (sc *secureConn) SetDeadline(t time.Time) error      { return sc.conn.SetDeadline(t) }
func (sc *secureConn) SetReadDeadline(t time.Time) error  { return sc.conn.SetReadDeadline(t) }
func (sc *secureConn) SetWriteDeadline(t time.Time) error { return sc.conn.SetWriteDeadline(t) }

// authLine is what goes on the wire instead of the token. The token embeds the
// session key, so sending it in clear would hand the key to any relay operator
// or to whoever answers a candidate address; a hash proves knowledge without
// revealing it.
func authLine(token string) string {
	h := sha256.Sum256([]byte("litedrop-auth-v1:" + strings.TrimSpace(token)))
	return "AUTH " + hex.EncodeToString(h[:])
}

func sendTokenLine(conn net.Conn, token string) error {
	line := authLine(token) + "\n"
	if err := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte(line)); err != nil {
		return err
	}
	return conn.SetWriteDeadline(time.Time{})
}
func tuneTCP(c net.Conn) {
	tcp, ok := c.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tcp.SetKeepAlive(true)
}
