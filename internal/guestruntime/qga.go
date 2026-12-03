package guestruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"
)

// AgentClient speaks the qemu-guest-agent wire protocol over the supervisor's
// private virtio-serial socket. The image restricts the agent to
// guest-sync-delimited, guest-ping, guest-exec and guest-exec-status; only the
// supervisor can reach this socket inside its 0700 state directory.
type AgentClient struct {
	socket string
}

func NewAgentClient(socket string) *AgentClient { return &AgentClient{socket: socket} }

func (a *AgentClient) Ping(ctx context.Context) error {
	return a.withAgent(ctx, func(c *agentConn) error {
		return c.call("guest-ping", nil, nil)
	})
}

// Operation is one guest agent reply. Output is the operation's JSON body and
// Timing the bounded phase record the agent appended. A failed operation still
// reports its last completed phase, and never raw guest or application text.
type Operation struct {
	Output []byte
	Timing *Timing
}

// Exec runs the packaged guest agent operation and returns its bounded JSON
// reply plus the typed timing record. Any truncation, non-zero exit, or
// oversized output is a failure: the caller never interprets partial guest
// output, and guest stdout/stderr text is never relayed.
func (a *AgentClient) Exec(ctx context.Context, path string, args []string, maxOutput int64) (Operation, error) {
	var reply Operation
	err := a.withAgent(ctx, func(c *agentConn) error {
		var started struct {
			PID int `json:"pid"`
		}
		if err := c.call("guest-exec", map[string]any{
			"path": path, "arg": args, "capture-output": true,
		}, &started); err != nil {
			return err
		}
		if started.PID <= 0 {
			return fmt.Errorf("guest agent did not start the runtime operation")
		}
		for {
			// only the bounded stdout channel is read: guest stderr is never
			// interpreted, relayed or logged.
			var status struct {
				Exited    bool   `json:"exited"`
				ExitCode  *int   `json:"exitcode"`
				OutData   []byte `json:"out-data"`
				Truncated bool   `json:"out-truncated"`
			}
			if err := c.call("guest-exec-status", map[string]any{"pid": started.PID}, &status); err != nil {
				return err
			}
			if status.Exited {
				output, timing := StripTimingTrailer(status.OutData)
				if status.Truncated {
					output, timing = nil, nil
				}
				if status.ExitCode == nil || *status.ExitCode != 0 {
					reply = Operation{Timing: timing}
					return fmt.Errorf("guest runtime operation failed")
				}
				if status.Truncated || int64(len(status.OutData)) > maxOutput {
					return fmt.Errorf("guest runtime operation output exceeded its bound")
				}
				reply = Operation{Output: output, Timing: timing}
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(75 * time.Millisecond):
			}
		}
	})
	return reply, err
}

type agentConn struct {
	enc *json.Encoder
	dec *json.Decoder
}

func (a *AgentClient) withAgent(ctx context.Context, fn func(*agentConn) error) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", a.socket)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// A virtio stream can retain partial output from a previous timed-out
	// connection. Discard it until this connection's delimited sync reply.
	reader := bufio.NewReader(io.LimitReader(conn, MaxHandshakeBytes))
	enc := json.NewEncoder(conn)
	token := time.Now().UnixNano()
	if _, err := conn.Write([]byte{0xff}); err != nil {
		return err
	}
	if err := enc.Encode(map[string]any{
		"execute": "guest-sync-delimited", "arguments": map[string]int64{"id": token},
	}); err != nil {
		return err
	}
	for {
		if _, err := reader.ReadBytes(0xff); err != nil {
			return err
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return err
		}
		var reply struct{ Return int64 }
		if json.Unmarshal(line, &reply) == nil && reply.Return == token {
			return fn(&agentConn{enc, json.NewDecoder(reader)})
		}
	}
}

func (c *agentConn) call(command string, args map[string]any, result any) error {
	if err := c.enc.Encode(struct {
		Execute   string         `json:"execute"`
		Arguments map[string]any `json:"arguments,omitempty"`
	}{command, args}); err != nil {
		return err
	}
	var reply struct {
		Return json.RawMessage
		Error  *struct{ Desc string }
	}
	if err := c.dec.Decode(&reply); err != nil {
		return err
	}
	if reply.Error != nil {
		return fmt.Errorf("guest agent %s: %s", command, reply.Error.Desc)
	}
	if result != nil {
		if len(reply.Return) == 0 {
			return fmt.Errorf("guest agent %s missing reply", command)
		}
		return json.Unmarshal(reply.Return, result)
	}
	return nil
}
