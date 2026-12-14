package mobile

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nbd-wtf/go-nostr"
	qrcode "github.com/skip2/go-qrcode"
	"github.com/xtaci/smux"
)

type sendSource struct {
	path      string
	readable  *os.File
	file      fileMeta
	dir       *dirSource
	manifest  []byte
	completed chan struct{}
	hashed    atomic.Int64
	sum       string
	hashErr   error
}

func (s *sendSource) open() (io.ReaderAt, io.Closer, error) {
	if s.readable != nil {
		return s.readable, io.NopCloser(strings.NewReader("")), nil
	}
	if s.dir != nil {
		reader := s.dir.clone()
		return reader, reader, nil
	}
	file, err := os.Open(s.path)
	return file, file, err
}

// Send serves a selected file or folder until the user cancels the operation.
func (op *Operation) Send(path, name, hosts, relay string, observer Observer) error {
	return op.send(path, nil, name, hosts, relay, observer)
}

// SendDescriptor takes ownership of an Android descriptor that supports ReadAt.
func (op *Operation) SendDescriptor(fd int64, name, hosts, relay string, observer Observer) error {
	file := os.NewFile(uintptr(fd), name)
	if file == nil {
		return appError("documentReadFailed")
	}
	defer file.Close()
	return op.send("", file, name, hosts, relay, observer)
}

func (op *Operation) send(path string, readable *os.File, name, hosts, relay string, observer Observer) error {
	if err := op.ctx.Err(); err != nil {
		return err
	}
	if !validName(name) {
		return appError("unsupportedFileName")
	}
	if relay != "" && !validAddress(relay) {
		return appError("invalidRelayAddress")
	}
	var info os.FileInfo
	var err error
	if readable != nil {
		info, err = readable.Stat()
	} else {
		info, err = os.Stat(path)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(op.ctx)
	defer cancel()
	source := &sendSource{path: path, readable: readable, completed: make(chan struct{}), file: fileMeta{
		Name: name, Size: info.Size(), SHA256: pendingSHAHex, IsDir: info.IsDir(),
	}}
	emit(observer, event{Phase: "preparing", Name: name})
	if info.IsDir() {
		manifest, total, err := buildManifest(ctx, path)
		if err != nil {
			return err
		}
		source.manifest, err = encodeManifest(manifest)
		if err != nil {
			return err
		}
		source.file.Size = total
		source.dir = newDirSource(path, manifest)
	}
	go func() {
		defer close(source.completed)
		reader, closeReader, err := source.open()
		if err != nil {
			source.hashErr = err
			return
		}
		defer closeReader.Close()
		source.sum, source.hashErr = hashSource(ctx, reader, source.file.Size, source.hashed.Store)
	}()
	defer func() {
		cancel()
		<-source.completed
	}()
	return runSender(ctx, source, hosts, relay, observer)
}

func runSender(ctx context.Context, source *sendSource, hosts, relay string, observer Observer) error {
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", ":0")
	if err != nil {
		return err
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	addresses := localAddresses(hosts, port)
	nostrKey := nostr.GeneratePrivateKey()
	publicKey, err := nostr.GetPublicKey(nostrKey)
	if err != nil {
		return err
	}
	sess := session{File: source.file, Ts: time.Now().Unix(), NostrPubKey: publicKey}
	if len(addresses) > 0 {
		sess.Addr, sess.AltAddrs = addresses[0], addresses[1:]
	}
	var relayID string
	if relay != "" {
		var id [6]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		relayID = hex.EncodeToString(id[:])
		sess.Relay = fmt.Sprintf("relay://%s/%s", relay, relayID)
	}
	setup, cancelSetup := context.WithTimeout(ctx, 10*time.Second)
	var acceptRelayed func(context.Context) <-chan net.Conn
	sess.STDeviceID, sess.STRelays, acceptRelayed, _ = stSenderSetup(setup, false)
	cancelSetup()
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(addresses) == 0 && relay == "" && acceptRelayed == nil {
		return appError("noSendAddress")
	}
	token, key, err := createToken(sess)
	if err != nil {
		return err
	}
	expected := authLine(token)
	state := event{Phase: "sharing", Name: source.file.Name, LongCode: token, Total: source.file.Size}
	emit(observer, state)

	servingCtx, stopServing := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		stopServing()
		_ = listener.Close()
		workers.Wait()
	}()
	var progressMu sync.Mutex
	var bytesSent int64
	var lastProgress time.Time
	serve := func(connCtx context.Context, conn net.Conn, route string, relayed bool) bool {
		return serveSender(connCtx, conn, source, expected, key, relayed, func(n int64) {
			progressMu.Lock()
			defer progressMu.Unlock()
			bytesSent += n
			if time.Since(lastProgress) >= 200*time.Millisecond || bytesSent == source.file.Size {
				lastProgress = time.Now()
				emit(observer, event{Phase: "sending", Route: route, Name: source.file.Name, Done: bytesSent, Total: source.file.Size})
			}
		})
	}
	slots := make(chan struct{}, 10)
	startWorker := func(conn net.Conn, route string) {
		select {
		case slots <- struct{}{}:
			workers.Go(func() {
				defer func() { <-slots }()
				serve(servingCtx, conn, route, false)
			})
		default:
			_ = conn.Close()
		}
	}
	workers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			startWorker(conn, "direct")
		}
	})
	if acceptRelayed != nil {
		relayed := acceptRelayed(servingCtx)
		workers.Go(func() {
			for conn := range relayed {
				startWorker(conn, "syncthing")
			}
		})
	}
	if relay != "" {
		workers.Go(func() { registerRelay(servingCtx, relay, relayID, serve) })
	}
	responses := nostrSubscribeResponses(servingCtx, defaultNostrRelays, nostrKey, key)
	workers.Go(func() {
		seen := make(map[string]bool)
		peers := make(chan struct{}, 4)
		answer := func(signal reverseSignal) {
			// A receiver uses a fresh key per attempt. Relays replay the same offer.
			if seen[signal.author] || signal.createdAt < time.Now().Unix()-60 ||
				signal.ICE.User == "" || signal.ICE.Password == "" || len(signal.ICE.Candidates) > 64 {
				return
			}
			select {
			case peers <- struct{}{}:
				seen[signal.author] = true
			default:
				return
			}
			workers.Go(func() {
				defer func() { <-peers }()
				runPeer(servingCtx, nostrKey, signal.author, key, signal.ICE, "auto", func(route string, mux *smux.Session) {
					stop := context.AfterFunc(servingCtx, func() { mux.Close() })
					defer stop()
					for {
						stream, err := mux.AcceptStream()
						if err != nil {
							return
						}
						startWorker(stream, route)
					}
				})
			})
		}
		acceptReverse(servingCtx, responses,
			func(ctx context.Context, conn net.Conn) bool { return serve(ctx, conn, "reverse", false) },
			func(status string) { emit(observer, event{ReverseStatus: status}) }, answer)
	})
	workers.Go(func() {
		_ = nostrPublishAddrs(servingCtx, nostrKey, key, addresses, sess.Relay, sess.STDeviceID, sess.STRelays, false)
	})
	workers.Go(func() {
		short, qr, err := publishShareCode(servingCtx, nostrKey, token)
		if err == nil && servingCtx.Err() == nil {
			emit(observer, event{ShortCode: short, QR: qr})
		} else if servingCtx.Err() == nil {
			emit(observer, event{ShortUnavailable: true})
		}
	})
	<-ctx.Done()
	return ctx.Err()
}

func publishShareCode(ctx context.Context, secret, token string) (string, string, error) {
	chars, err := randomShortTokenChars(shortTokenGroups * shortTokenGroupSize)
	if err != nil {
		return "", "", err
	}
	id := chars[:shortTokenIDChars]
	key := shortTokenKey(id, chars[shortTokenIDChars:])
	short := groupToken(chars, shortTokenGroupSize)
	limited, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := nostrPublishShortToken(limited, secret, id, key, token, false); err != nil {
		return "", "", err
	}
	png, err := qrcode.Encode(short, qrcode.Medium, 320)
	return short, base64.StdEncoding.EncodeToString(png), err
}

func serveSender(ctx context.Context, raw net.Conn, source *sendSource, expected string, key []byte, relayed bool, progress func(int64)) bool {
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	_ = raw.SetReadDeadline(time.Now().Add(25 * time.Second))
	reader := bufio.NewReader(raw)
	if relayed {
		if line, err := readLine(reader); err != nil || !strings.HasPrefix(line, "OK ") {
			return false
		}
	}
	line, err := readLine(reader)
	if err != nil || subtle.ConstantTimeCompare([]byte(line), []byte(expected)) != 1 {
		return false
	}
	tuneTCP(raw)
	secure, err := newSecureConn(raw, reader, key, true)
	if err != nil {
		return false
	}
	serveCommands(ctx, secure, source, progress)
	return true
}

func serveCommands(ctx context.Context, secure *secureConn, source *sendSource, progress func(int64)) {
	reader := bufio.NewReader(secure)
	data, closer, err := source.open()
	if err != nil {
		return
	}
	defer closer.Close()
	buf := make([]byte, 256<<10)
	for ctx.Err() == nil {
		command, err := readLine(reader)
		if err != nil || command == "DONE" {
			return
		}
		_ = secure.SetWriteDeadline(time.Now().Add(30 * time.Second))
		switch command {
		case "HASH", "HASH +":
			err = replyHash(ctx, secure, source, command == "HASH +")
		case "MANIFEST":
			if source.manifest == nil {
				_, _ = io.WriteString(secure, "ERR nodir\n")
				return
			}
			if _, err = fmt.Fprintf(secure, "MANIFEST %d\n", len(source.manifest)); err == nil {
				_, err = secure.Write(source.manifest)
			}
		default:
			err = replyRange(secure, command, source.file.Size, data, buf, progress)
		}
		if err != nil {
			return
		}
	}
}

func replyHash(ctx context.Context, conn net.Conn, source *sendSource, progress bool) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-source.completed:
			if source.hashErr != nil {
				_, _ = io.WriteString(conn, "ERR hash\n")
				return source.hashErr
			}
			_, err := fmt.Fprintf(conn, "HASH %s\n", source.sum)
			return err
		case <-ticker.C:
			line := "WAIT\n"
			if progress {
				line = fmt.Sprintf("WAIT %d %d\n", source.hashed.Load(), source.file.Size)
			}
			if _, err := io.WriteString(conn, line); err != nil {
				return err
			}
		}
	}
}

func replyRange(conn net.Conn, command string, size int64, source io.ReaderAt, buf []byte, progress func(int64)) error {
	fields := strings.Fields(command)
	if len(fields) != 3 || (fields[0] != "RANGE" && fields[0] != "SUM") {
		_, _ = io.WriteString(conn, "ERR invalid\n")
		return errors.New("invalid command")
	}
	offset, offsetErr := strconv.ParseInt(fields[1], 10, 64)
	length, lengthErr := strconv.ParseInt(fields[2], 10, 64)
	if offsetErr != nil || lengthErr != nil || offset < 0 || offset > size || length < 0 || length > size-offset {
		_, _ = io.WriteString(conn, "ERR range\n")
		return errors.New("invalid range")
	}
	reader := io.NewSectionReader(source, offset, length)
	if fields[0] == "SUM" {
		hash := sha256.New()
		if _, err := io.CopyBuffer(hash, reader, buf); err != nil {
			return err
		}
		_, err := fmt.Fprintf(conn, "SUM %x\n", hash.Sum(nil))
		return err
	}
	if _, err := io.WriteString(conn, "OK\n"); err != nil {
		return err
	}
	for sent := int64(0); sent < length; {
		chunk := buf[:min(int64(len(buf)), length-sent)]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if _, err := conn.Write(chunk); err != nil {
			return err
		}
		sent += int64(len(chunk))
		progress(int64(len(chunk)))
	}
	return nil
}

func registerRelay(ctx context.Context, relay, id string, serve func(context.Context, net.Conn, string, bool) bool) {
	for ctx.Err() == nil {
		dialer := net.Dialer{Timeout: 5 * time.Second}
		if conn, err := dialer.DialContext(ctx, "tcp", relay); err == nil {
			stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(conn, "REGISTER %s\n", id); err == nil {
				serve(ctx, conn, "litedrop", true)
			} else {
				_ = conn.Close()
			}
			stop()
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
}
