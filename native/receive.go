package mobile

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const blockSize int64 = 2 << 20

type checkpoint struct {
	Offset   int64  `json:"offset"`
	Manifest string `json:"manifest,omitempty"`
	Verified bool   `json:"verified,omitempty"`
}

// Receive returns the private, verified file or tree. Android exports it via SAF.
func (op *Operation) Receive(token, root, hosts, mode string, observer Observer) (string, error) {
	sess, key, canonical, err := op.resolve(token)
	if err != nil {
		return "", err
	}
	keyHash := sha256.Sum256([]byte(canonical))
	dir := filepath.Join(root, hex.EncodeToString(keyHash[:]))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("%w: %w", appError("receiveStorageFailed"), err)
	}
	statePath := filepath.Join(dir, "resume.json")
	resultPath := filepath.Join(dir, "payload")
	if readCheckpoint(statePath).Verified {
		if info, err := os.Stat(resultPath); err == nil && info.IsDir() == sess.File.IsDir && (info.IsDir() || info.Size() == sess.File.Size) {
			return resultPath, nil
		}
	}
	routes := []string{"auto", "litedrop", "syncthing"}
	if mode != "" && mode != "auto" {
		routes = []string{mode}
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			emit(observer, event{Phase: "retry"})
			select {
			case <-op.ctx.Done():
				return "", op.ctx.Err()
			case <-time.After(time.Second):
			}
		}
		r := newReceiver(op.ctx, sess, canonical, key, hosts, observer)
		refreshed := false
		for _, route := range routes {
			if err := op.ctx.Err(); err != nil {
				return "", err
			}
			if (route == "litedrop" || route == "syncthing") && !refreshed {
				r.refresh()
				refreshed = true
			}
			var stream *transferStream
			var err error
			if route == "auto" || route == "ice" || route == "punch" {
				stream, route, err = r.connectPeer(route)
			} else {
				stream, err = r.open(route)
			}
			if err != nil {
				if lastErr == nil {
					lastErr = appError("connectionFailed")
				}
				continue
			}
			err = receiveData(op.ctx, stream, sess.File, resultPath, statePath, route, observer)
			finishStream(stream)
			if err == nil {
				return resultPath, nil
			}
			lastErr = err
			var pathErr *os.PathError
			if errors.As(err, &pathErr) && !errors.Is(err, os.ErrDeadlineExceeded) {
				return "", fmt.Errorf("%w: %w", appError("receiveStorageFailed"), pathErr.Err)
			}
		}
	}
	if op.ctx.Err() != nil {
		return "", op.ctx.Err()
	}
	var message appError
	if errors.As(lastErr, &message) {
		return "", message
	}
	return "", fmt.Errorf("%w: %w", appError("receiveInterrupted"), lastErr)
}

func receiveData(ctx context.Context, stream *transferStream, file fileMeta, path, statePath, route string, observer Observer) error {
	state := readCheckpoint(statePath)
	var target io.WriterAt
	var source io.ReaderAt
	var syncWrites func() error
	if file.IsDir {
		manifest, err := requestDirectory(stream, file.Size)
		if err != nil {
			return err
		}
		fingerprint := manifestSHA(manifest)
		if state.Manifest != fingerprint {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			state = checkpoint{Manifest: fingerprint}
			if err := writeCheckpoint(statePath, state); err != nil {
				return err
			}
		}
		if err := createTree(ctx, path, manifest); err != nil {
			return err
		}
		writer := newDirWriter(path, manifest)
		reader := newDirSource(path, manifest)
		defer writer.Close()
		defer reader.Close()
		target, source, syncWrites = writer, reader, writer.Sync
	} else {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if info, err := f.Stat(); err != nil || info.Size() != file.Size {
			state = checkpoint{}
			if err := writeCheckpoint(statePath, state); err != nil {
				return err
			}
			if err := f.Truncate(file.Size); err != nil {
				return err
			}
		}
		target, source, syncWrites = f, f, f.Sync
	}
	if state.Offset < 0 || state.Offset > file.Size || (state.Offset != file.Size && state.Offset%blockSize != 0) {
		state.Offset = 0
	}
	state.Verified = false
	progress := event{Phase: "receiving", Name: file.Name, Route: route, Total: file.Size, Done: state.Offset}
	emit(observer, progress)
	buf := make([]byte, blockSize)
	for state.Offset < file.Size {
		length := min(blockSize, file.Size-state.Offset)
		if err := stream.requestRange(state.Offset, length); err != nil {
			return err
		}
		data := buf[:length]
		if _, err := io.ReadFull(stream.lines, data); err != nil {
			return err
		}
		if _, err := target.WriteAt(data, state.Offset); err != nil {
			return err
		}
		if err := syncWrites(); err != nil {
			return err
		}
		state.Offset += length
		if err := writeCheckpoint(statePath, state); err != nil {
			return err
		}
		progress.Done = state.Offset
		emit(observer, progress)
	}
	expected := file.SHA256
	if expected == pendingSHAHex {
		expectedHash, err := senderHash(stream, route, observer)
		if err != nil {
			return err
		}
		expected = expectedHash
	}
	emit(observer, event{Phase: "verifying", Total: file.Size, Route: route})
	got, err := hashSource(ctx, source, file.Size, nil)
	if err != nil {
		return err
	}
	if got != expected {
		state.Offset = 0
		if err := writeCheckpoint(statePath, state); err != nil {
			return err
		}
		return appError("checksumMismatch")
	}
	state.Verified = true
	return writeCheckpoint(statePath, state)
}

func senderHash(stream *transferStream, route string, observer Observer) (string, error) {
	if err := stream.command("HASH +\n"); err != nil {
		return "", err
	}
	emit(observer, event{Phase: "waitingHash", Route: route})
	for {
		line, err := readLine(stream.lines)
		if err != nil {
			return "", err
		}
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "WAIT" {
			if len(fields) == 3 {
				done, _ := strconv.ParseInt(fields[1], 10, 64)
				total, _ := strconv.ParseInt(fields[2], 10, 64)
				emit(observer, event{Phase: "waitingHash", Route: route, Done: done, Total: total})
			}
			continue
		}
		if len(fields) == 2 && fields[0] == "HASH" {
			if raw, err := hex.DecodeString(fields[1]); err == nil && len(raw) == sha256.Size {
				return strings.ToLower(fields[1]), nil
			}
		}
		return "", appError("checksumMissing")
	}
}

func requestDirectory(s *transferStream, total int64) ([]manifestEntry, error) {
	if err := s.command("MANIFEST\n"); err != nil {
		return nil, err
	}
	line, err := readLine(s.lines)
	if err != nil {
		return nil, err
	}
	var length int64
	if _, err := fmt.Sscanf(line, "MANIFEST %d", &length); err != nil || length <= 0 || length > 32<<20 {
		return nil, appError("invalidManifest")
	}
	compressed := &io.LimitedReader{R: s.lines, N: length}
	reader, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	plain := &io.LimitedReader{R: reader, N: 64 << 20}
	var manifest []manifestEntry
	decoder := json.NewDecoder(plain)
	if err := decoder.Decode(&manifest); err != nil {
		return nil, appError("invalidManifest")
	}
	if decoder.Decode(new(any)) != io.EOF || plain.N == 0 || compressed.N != 0 {
		return nil, appError("invalidManifest")
	}
	seen := make(map[string]bool, len(manifest))
	for _, entry := range manifest {
		if sanitizeRelPath(entry.Path) != nil || seen[entry.Path] || entry.Size < 0 || entry.Size > total || (entry.Dir && entry.Size != 0) {
			return nil, appError("invalidManifest")
		}
		for _, name := range strings.Split(entry.Path, "/") {
			if !validName(name) {
				return nil, appError("invalidManifest")
			}
		}
		seen[entry.Path] = true
		total -= entry.Size
	}
	if total != 0 {
		return nil, appError("invalidManifest")
	}
	return manifest, nil
}

func createTree(ctx context.Context, root string, manifest []manifestEntry) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	for _, entry := range manifest {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(root, filepath.FromSlash(entry.Path))
		if entry.Dir {
			if err := os.MkdirAll(path, 0700); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		err = file.Truncate(entry.Size)
		closeErr := file.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return err
		}
	}
	return nil
}

func hashSource(ctx context.Context, source io.ReaderAt, size int64, progress func(int64)) (string, error) {
	hash := sha256.New()
	reader := io.NewSectionReader(source, 0, size)
	buf := make([]byte, 256<<10)
	for done := int64(0); done < size; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := io.ReadFull(reader, buf[:min(int64(len(buf)), size-done)])
		if err != nil {
			return "", err
		}
		_, _ = hash.Write(buf[:n])
		done += int64(n)
		if progress != nil {
			progress(done)
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func readCheckpoint(path string) checkpoint {
	var result checkpoint
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &result)
	}
	return result
}

func writeCheckpoint(path string, value checkpoint) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
