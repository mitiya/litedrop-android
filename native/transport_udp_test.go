package mobile

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/ice/v4"
)

// Two real ICE endpoints, without public STUN servers or Nostr.
func TestICEKCPTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	agent := func() (*ice.Agent, *iceSignal) {
		a, err := ice.NewAgent(&ice.AgentConfig{
			NetworkTypes:   []ice.NetworkType{ice.NetworkTypeUDP4},
			CandidateTypes: []ice.CandidateType{ice.CandidateTypeHost},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close() })
		s, err := gatherICE(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		return a, s
	}
	a, offer := agent()
	b, answer := agent()
	data := bytes.Repeat([]byte("litedrop!"), 300000)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	source := newTestSource(t, src, false, int64(len(data)))
	sess := session{File: source.file}
	token, key, err := createToken(sess)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := connectICE(ctx, b, offer, true)
		if err != nil {
			cancel()
			return
		}
		m, err := udpMux(c, key, offer.User, answer.User, true)
		if err != nil {
			cancel()
			return
		}
		defer m.Close()
		stop := context.AfterFunc(ctx, func() { m.Close() })
		defer stop()
		for {
			stream, err := m.AcceptStream()
			if err != nil {
				return
			}
			go serveSender(ctx, stream, source, authLine(token), key, false, func(int64) {})
		}
	}()
	probe, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	c, err := connectICE(probe, a, answer, false)
	if err != nil {
		t.Fatal(err)
	}
	m, err := udpMux(c, key, offer.User, answer.User, false)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	client := newReceiver(ctx, sess, token, key, "", nil)
	open := func() *transferStream {
		conn, err := m.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		stream, err := client.handshake(probe, conn, bufio.NewReader(conn))
		if err != nil {
			t.Fatal(err)
		}
		return stream
	}
	finishStream(open())
	stream := open()
	stream.mux = m
	stopProbe()
	dst := filepath.Join(dir, "dst")
	if err := receiveData(ctx, stream, sess.File, dst, filepath.Join(dir, "resume.json"), "ice", nil); err != nil {
		t.Fatal(err)
	}
	finishStream(stream)
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(data, got) || !m.IsClosed() {
		t.Fatalf("transfer or mux cleanup failed: %v", err)
	}
}
