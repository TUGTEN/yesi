// Package transport implements the bounded v1 control stream. Callers select the
// grant from trusted configuration; it is never accepted from the wire.
package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
)

// Decode reads exactly one bounded JSON value, rejecting unknown and duplicate fields.
func Decode(r io.Reader, max int64, dst any) error {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > max {
		return errors.New("message too large")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if err = unique(d); err != nil {
		return err
	}
	if _, err = d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(dst)
}
func unique(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := []string{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return e
			}
			s, ok := k.(string)
			if !ok {
				return errors.New("duplicate or invalid key")
			}
			for _, previous := range seen {
				if strings.EqualFold(previous, s) {
					return errors.New("duplicate or invalid key")
				}
			}
			seen = append(seen, s)
			if e = unique(d); e != nil {
				return e
			}
		}
		_, err = d.Token()
		return err
	case '[':
		for d.More() {
			if err = unique(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	default:
		return errors.New("invalid JSON")
	}
}

// ServeStream handles one request. Input must end at EOF; output contains one reply.
func ServeStream(ctx context.Context, in io.Reader, out io.Writer, grant contract.Grant, control contract.Control) error {
	var req contract.Request
	var reply contract.Reply
	if err := Decode(in, contract.MaxRequestBytes, &req); err != nil {
		reply = contract.Failure(contract.InvalidRequest, "invalid request")
	} else if p := req.Validate(); p != nil {
		reply = contract.Reply{Version: contract.ProtocolVersion, Problem: p}
	} else if !grant.Allows(req.Verb) {
		reply = contract.Failure(contract.Unauthorized, "grant does not allow this operation")
	} else {
		reply = control.Handle(ctx, grant, req)
	}
	return writeReply(out, reply)
}

// Serve accepts streams on an existing listener. The caller must secure the
// socket and preselect its grant. Cancellation closes the listener and clients.
func Serve(ctx context.Context, listener net.Listener, grant contract.Grant, control contract.Control) error {
	const maxClients = 64
	slots := make(chan struct{}, maxClients)
	var wg sync.WaitGroup
	var mu sync.Mutex
	clients := map[net.Conn]bool{}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			listener.Close()
			mu.Lock()
			for c := range clients {
				c.Close()
			}
			mu.Unlock()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		mu.Lock()
		for c := range clients {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}()
	for {
		c, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		mu.Lock()
		if ctx.Err() != nil {
			mu.Unlock()
			c.Close()
			<-slots
			return nil
		}
		clients[c] = true
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer func() { mu.Lock(); delete(clients, c); mu.Unlock(); c.Close() }()
			serveUnix(ctx, c, grant, control)
		}()
	}
}

// UnixRequest sends one length-prefixed local request without half-closing the
// connection. Cancellation closes the socket, cancelling the server handler.
func UnixRequest(ctx context.Context, socket string, req contract.Request) (contract.Reply, error) {
	var reply contract.Reply
	b, err := json.Marshal(req)
	if err != nil {
		return reply, err
	}
	if len(b) > contract.MaxRequestBytes {
		return reply, errors.New("request too large")
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return reply, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(b)))
	if err = writeAll(c, header[:]); err != nil {
		return reply, err
	}
	if err = writeAll(c, b); err != nil {
		return reply, err
	}
	if err = Decode(c, contract.MaxReplyBytes, &reply); err != nil {
		return reply, err
	}
	if reply.Version != contract.ProtocolVersion || (reply.OK && reply.Problem != nil) || (!reply.OK && (reply.Problem == nil || reply.Problem.Reason == "")) {
		return reply, errors.New("invalid reply")
	}
	return reply, nil
}
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func serveUnix(parent context.Context, c net.Conn, grant contract.Grant, control contract.Control) {
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var header [4]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(header[:])
	if n == 0 || n > contract.MaxRequestBytes {
		return
	}
	b := make([]byte, int(n))
	if _, err := io.ReadFull(c, b); err != nil {
		return
	}
	c.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	// A local client must not send anything after its frame. EOF or any extra
	// bytes invalidate the stream and cancel only this request's context.
	go func() { var extra [1]byte; c.Read(extra[:]); cancel() }()
	ServeStream(ctx, bytes.NewReader(b), c, grant, control)
}

// Bridge forwards one EOF-terminated SSH JSON request to a preselected Unix
// socket. The caller owns signal/disconnect cancellation and socket selection.
func Bridge(ctx context.Context, socket string, in io.Reader, out io.Writer) error {
	var req contract.Request
	if err := Decode(in, contract.MaxRequestBytes, &req); err != nil {
		return writeReply(out, contract.Failure(contract.InvalidRequest, "invalid request"))
	}
	if p := req.Validate(); p != nil {
		return writeReply(out, contract.Reply{Version: contract.ProtocolVersion, Problem: p})
	}
	reply, err := UnixRequest(ctx, socket, req)
	if err != nil {
		return err
	}
	return writeReply(out, reply)
}
func writeReply(out io.Writer, reply contract.Reply) error {
	b, err := json.Marshal(reply)
	if err != nil || len(b)+1 > contract.MaxReplyBytes {
		b, _ = json.Marshal(contract.Failure(contract.InternalError, "reply unavailable"))
	}
	return writeAll(out, append(b, '\n'))
}
