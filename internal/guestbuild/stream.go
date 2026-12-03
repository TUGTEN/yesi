package guestbuild

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
)

// statusLines is the fixed guest status: store root, entrypoint, export byte
// length and export digest, each newline-terminated.
const statusLines = 4

// maxMetaBytes bounds the guest status.
const maxMetaBytes int64 = 1024

// guestStreams are the two host-side endpoints the pinned image connects to.
// The guest never sees a host file: the closure crosses the export socket and
// the build status crosses the meta socket.
type guestStreams struct {
	export, meta         *net.UnixListener
	exportPath, metaPath string
}

func newStreams(dir string) (*guestStreams, error) {
	s := &guestStreams{exportPath: filepath.Join(dir, "export.sock"), metaPath: filepath.Join(dir, "meta.sock")}
	for _, path := range []string{s.exportPath, s.metaPath} {
		if len(path) >= 100 {
			return nil, errors.New("builder workspace path is too long for a local socket")
		}
	}
	listen := func(path string) (*net.UnixListener, error) {
		return net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	}
	var err error
	if s.export, err = listen(s.exportPath); err != nil {
		return nil, errors.New("cannot create the guest export endpoint")
	}
	if s.meta, err = listen(s.metaPath); err != nil {
		s.export.Close()
		return nil, errors.New("cannot create the guest status endpoint")
	}
	return s, nil
}

func (s *guestStreams) close() {
	if s.export != nil {
		_ = s.export.Close()
	}
	if s.meta != nil {
		_ = s.meta.Close()
	}
}

// acceptGuest waits for the pinned image to connect one stream. It stops
// waiting when the caller is canceled or the guest process is reaped, so a
// guest that never starts cannot hold the build until the deadline.
func acceptGuest(ctx context.Context, listener *net.UnixListener, gone <-chan struct{}) (*net.UnixConn, error) {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-gone:
			_ = listener.Close()
		case <-stop:
		}
	}()
	conn, err := listener.AcceptUnix()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		select {
		case <-gone:
			return nil, errors.New("guest exited before opening its streams")
		default:
		}
		return nil, errors.New("cannot accept the guest connection")
	}
	return conn, nil
}

// readStatus reads the guest status until its four newline-terminated lines are
// complete. It does not wait for the guest to power off, and it never reads
// more than the status bound.
func readStatus(r io.Reader, max int64) ([]byte, error) {
	reader := bufio.NewReaderSize(io.LimitReader(r, max), 64)
	status := make([]byte, 0, 64)
	lines := 0
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errors.New("guest status ended early")
			}
			return nil, err
		}
		status = append(status, b)
		if b == '\n' {
			lines++
			if lines == statusLines {
				return status, nil
			}
		}
	}
}
