// Package transport implements the bounded v1 control stream. Callers select the
// grant from trusted configuration; it is never accepted from the wire.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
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
		seen := map[string]bool{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return e
			}
			s, ok := k.(string)
			if !ok || seen[s] {
				return errors.New("duplicate or invalid key")
			}
			seen[s] = true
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
	b, err := json.Marshal(reply)
	if err != nil || len(b)+1 > contract.MaxReplyBytes {
		b, _ = json.Marshal(contract.Failure(contract.InternalError, "reply unavailable"))
	}
	b = append(b, '\n')
	_, err = out.Write(b)
	return err
}

// Serve accepts streams on an existing listener. The caller must secure the
// socket and preselect its grant. Cancellation closes the listener and clients.
func Serve(ctx context.Context, listener net.Listener, grant contract.Grant, control contract.Control) error {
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
		mu.Lock()
		if ctx.Err() != nil {
			mu.Unlock()
			c.Close()
			return nil
		}
		clients[c] = true
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { mu.Lock(); delete(clients, c); mu.Unlock(); c.Close() }()
			c.SetDeadline(time.Now().Add(contract.MaxWait + 30*time.Second))
			ServeStream(ctx, c, c, grant, control)
		}()
	}
}
