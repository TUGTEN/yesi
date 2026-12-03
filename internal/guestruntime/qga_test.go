package guestruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// serveFakeAgent answers one qemu-guest-agent connection with scripted
// lifecycle replies. It exercises the supervisor's wire handling without QEMU.
func serveFakeAgent(t *testing.T, listener net.Listener, status map[string]any) {
	t.Helper()
	conn, err := listener.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	encoder := json.NewEncoder(conn)
	if _, err := reader.ReadBytes(0xff); err != nil {
		t.Errorf("missing sync marker: %v", err)
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Errorf("missing sync request: %v", err)
	}
	var syncRequest struct {
		Execute   string
		Arguments struct{ ID int64 }
	}
	if err := json.Unmarshal(line, &syncRequest); err != nil || syncRequest.Execute != "guest-sync-delimited" {
		t.Errorf("unexpected sync request: %s", line)
		return
	}
	if _, err := conn.Write([]byte{0xff}); err != nil {
		return
	}
	if err := encoder.Encode(map[string]any{"return": syncRequest.Arguments.ID}); err != nil {
		return
	}
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		var request struct{ Execute string }
		if err := json.Unmarshal(line, &request); err != nil {
			t.Errorf("unexpected request: %s", line)
			return
		}
		switch request.Execute {
		case "guest-ping":
			_ = encoder.Encode(map[string]any{"return": map[string]any{}})
		case "guest-exec":
			_ = encoder.Encode(map[string]any{"return": map[string]any{"pid": 7}})
		case "guest-exec-status":
			_ = encoder.Encode(map[string]any{"return": status})
		default:
			_ = encoder.Encode(map[string]any{"error": map[string]any{"desc": "unsupported"}})
		}
	}
}

func fakeAgentClient(t *testing.T, status map[string]any) *AgentClient {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "qga-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "a.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go serveFakeAgent(t, listener, status)
	return NewAgentClient(socket)
}

func TestAgentClientExecReturnsBoundedOutput(t *testing.T) {
	client := fakeAgentClient(t, map[string]any{"exited": true, "exitcode": 0, "out-data": []byte("ok")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, err := client.Exec(ctx, "/run/current-system/sw/bin/yesi-guest-runtime", []string{"agent", "inspect", "uuid"}, 1024)
	if err != nil || string(reply.Output) != "ok" || reply.Timing != nil {
		t.Fatalf("exec: %q %+v %v", reply.Output, reply.Timing, err)
	}
}

// timingTrailer renders the reserved activation record the guest agent appends.
func timingTrailer(t *testing.T, result, phase string) []byte {
	t.Helper()
	record := Timing{
		Version: TimingVersion, Result: result, Phase: phase,
		BootMS: 950, ImportMS: -1, ReadyMS: -1,
	}
	if phase == TimingPhaseDone {
		record.ImportMS, record.ReadyMS = 400, 500
	}
	line, err := EncodeTiming(record)
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func TestAgentClientExecReturnsStrippedTiming(t *testing.T) {
	report := []byte("{\"boot_id\":\"0b8f0a2e-4f3c-4a40-9d0e-7d5f4a0b1c2d\"}\n")
	output := append(append([]byte(nil), report...), timingTrailer(t, TimingResultOK, TimingPhaseDone)...)
	client := fakeAgentClient(t, map[string]any{"exited": true, "exitcode": 0, "out-data": output})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, err := client.Exec(ctx, "/run/current-system/sw/bin/yesi-guest-runtime", []string{"agent", "prepare", "uuid"}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if string(reply.Output) != string(report) {
		t.Fatalf("timing record was not stripped from the reply: %q", reply.Output)
	}
	if reply.Timing == nil || reply.Timing.Phase != TimingPhaseDone || reply.Timing.ImportMS != 400 ||
		reply.Timing.ReadyMS != 500 || reply.Timing.BootMS != 950 {
		t.Fatalf("unexpected timing: %+v", reply.Timing)
	}
}

func TestAgentClientExecRejectsFailure(t *testing.T) {
	cases := []struct {
		name   string
		status map[string]any
		want   string
	}{
		{"exit", map[string]any{"exited": true, "exitcode": 1, "err-data": []byte("notes panic: secret token")}, "guest runtime operation failed"},
		{"truncated", map[string]any{"exited": true, "exitcode": 0, "out-data": []byte("partial"), "out-truncated": true}, "guest runtime operation output exceeded its bound"},
		{"oversized", map[string]any{"exited": true, "exitcode": 0, "out-data": []byte(strings.Repeat("x", 64))}, "guest runtime operation output exceeded its bound"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := fakeAgentClient(t, tc.status)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reply, err := client.Exec(ctx, "/run/current-system/sw/bin/yesi-guest-runtime", []string{"agent", "inspect", "uuid"}, 8)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Contains(err.Error(), "secret token") {
				t.Fatalf("guest text was relayed: %v", err)
			}
			if reply.Timing != nil {
				t.Fatalf("unexpected timing for an unrecorded reply: %+v", reply.Timing)
			}
		})
	}
}

func TestAgentClientExecReportsFailedTiming(t *testing.T) {
	status := map[string]any{
		"exited": true, "exitcode": 1,
		"out-data": timingTrailer(t, TimingResultFailed, TimingPhaseStart),
		"err-data": []byte("nix-store: import failed for /nix/store/secret"),
	}
	client := fakeAgentClient(t, status)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, err := client.Exec(ctx, "/run/current-system/sw/bin/yesi-guest-runtime", []string{"agent", "prepare", "uuid"}, 4096)
	if err == nil {
		t.Fatal("failed guest operation was accepted")
	}
	if strings.Contains(err.Error(), "nix-store") || strings.Contains(err.Error(), "nix/store") {
		t.Fatalf("guest diagnostics were relayed: %v", err)
	}
	if reply.Timing == nil || reply.Timing.Result != TimingResultFailed || reply.Timing.Phase != TimingPhaseStart {
		t.Fatalf("failed operation did not report its last completed phase: %+v", reply.Timing)
	}
}

func TestAgentClientExecDropsInvalidTiming(t *testing.T) {
	// A reserved but unreadable record is discarded, not relayed and not
	// logged: the caller sees an untimed reply rather than guest bytes.
	output := append([]byte("{\"boot_id\":\"x\"}\n"), []byte(TimingPrefix+"not-json\n")...)
	client := fakeAgentClient(t, map[string]any{"exited": true, "exitcode": 0, "out-data": output})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, err := client.Exec(ctx, "/run/current-system/sw/bin/yesi-guest-runtime", []string{"agent", "inspect", "uuid"}, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Timing != nil {
		t.Fatalf("invalid timing was accepted: %+v", reply.Timing)
	}
	if string(reply.Output) != "{\"boot_id\":\"x\"}\n" {
		t.Fatalf("reserved line was relayed: %q", reply.Output)
	}
}

func TestAgentClientPing(t *testing.T) {
	client := fakeAgentClient(t, map[string]any{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}
