package mobile

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testObserver func(string)

func (observer testObserver) OnEvent(message string) { observer(message) }

func TestReceiveResumesVerifiedRanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	content := bytes.Repeat([]byte("0123456789"), 500_000)
	sourcePath := filepath.Join(t.TempDir(), "пример.txt")
	if err := os.WriteFile(sourcePath, content, 0600); err != nil {
		t.Fatal(err)
	}
	source := newTestSource(t, sourcePath, false, int64(len(content)))
	token := testSender(t, ctx, source)
	root := t.TempDir()
	op := NewOperation()
	_, err := op.Receive(token, root, "", "direct", testObserver(func(message string) {
		if bytes.Contains([]byte(message), []byte(`"done":2097152`)) {
			op.Cancel()
		}
	}))
	if err == nil {
		t.Fatal("first transfer should be canceled")
	}
	second := NewOperation()
	defer second.Cancel()
	foundCheckpoint := false
	firstProgress := true
	path, err := second.Receive(token, root, "", "direct", testObserver(func(message string) {
		if firstProgress && bytes.Contains([]byte(message), []byte(`"phase":"receiving"`)) {
			firstProgress = false
			foundCheckpoint = bytes.Contains([]byte(message), []byte(`"done":2097152`))
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !foundCheckpoint {
		t.Fatal("second transfer should start from saved range")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("file contents differ: %v", err)
	}
}

func TestReceiveDirectoryPreservesEmptyEntries(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "пустая"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"файл.txt": "данные", "пустой.txt": ""} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source := newTestSource(t, root, true, int64(len("данные")))
	token := testSender(t, ctx, source)
	op := NewOperation()
	defer op.Cancel()
	path, err := op.Receive(token, t.TempDir(), "", "direct", nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(path, "файл.txt"))
	if err != nil || string(got) != "данные" {
		t.Fatalf("unexpected file contents: %q, %v", got, err)
	}
	if info, err := os.Stat(filepath.Join(path, "пустой.txt")); err != nil || info.Size() != 0 {
		t.Fatal("empty file missing")
	}
	if info, err := os.Stat(filepath.Join(path, "пустая")); err != nil || !info.IsDir() {
		t.Fatal("empty directory missing")
	}
}

func newTestSource(t *testing.T, path string, directory bool, size int64) *sendSource {
	t.Helper()
	source := &sendSource{path: path, completed: make(chan struct{}), file: fileMeta{
		Name: filepath.Base(path), Size: size, SHA256: pendingSHAHex, IsDir: directory,
	}}
	if directory {
		manifest, _, err := buildManifest(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		source.dir = newDirSource(path, manifest)
		source.manifest, err = encodeManifest(manifest)
		if err != nil {
			t.Fatal(err)
		}
	}
	reader, closer, err := source.open()
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	source.sum, err = hashSource(t.Context(), reader, size, nil)
	if err != nil {
		t.Fatal(err)
	}
	close(source.completed)
	return source
}

func testSender(t *testing.T, ctx context.Context, source *sendSource) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	token, key, err := createToken(session{Addr: listener.Addr().String(), File: source.file})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSender(ctx, conn, source, authLine(token), key, false, func(int64) {})
		}
	}()
	return token
}

func TestRejectsOverflowingRange(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		_ = replyRange(server, "RANGE 9223372036854775807 1", 10, bytes.NewReader(nil), nil, func(int64) {})
		_ = server.Close()
	}()
	got, err := io.ReadAll(client)
	if err != nil || string(got) != "ERR range\n" {
		t.Fatalf("unexpected response %q: %v", got, err)
	}
}
