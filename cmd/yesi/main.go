package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/yesi-dev/yesi/internal/contract"
	"github.com/yesi-dev/yesi/internal/transport"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// Exit codes: 0 success, 2 invalid input, 3 authorization, 4 terminal
// operation failure, 5 timeout, 6 transport failure.
func code(r contract.Reason) int {
	switch r {
	case contract.InvalidRequest:
		return 2
	case contract.Unauthorized:
		return 3
	case contract.Timeout:
		return 5
	case contract.TransportError:
		return 6
	default:
		return 4
	}
}
func output(w io.Writer, reply contract.Reply) { json.NewEncoder(w).Encode(reply) }
func run(args []string, out, errout io.Writer) int {
	jsonMode := false
	for _, a := range args {
		if a == "--json" || a == "-json" {
			jsonMode = true
		}
	}
	fail := func(reason contract.Reason, msg string) int {
		r := contract.Failure(reason, msg)
		if jsonMode {
			output(out, r)
		} else {
			fmt.Fprintln(errout, string(reason)+": "+msg)
		}
		return code(reason)
	}
	if len(args) == 0 {
		return fail(contract.InvalidRequest, "expected enroll, status, logs, or wait")
	}
	verb := args[0]
	args = args[1:]
	req := contract.Request{Version: contract.ProtocolVersion}
	switch verb {
	case "enroll":
		req.Verb = contract.Enroll
	case "status":
		req.Verb = contract.Status
	case "logs":
		req.Verb = contract.Logs
	case "wait":
		if len(args) == 0 {
			return fail(contract.InvalidRequest, "expected wait build or wait ready")
		}
		switch args[0] {
		case "build":
			req.Verb = contract.WaitBuild
		case "ready":
			req.Verb = contract.WaitReady
		default:
			return fail(contract.InvalidRequest, "expected wait build or wait ready")
		}
		args = args[1:]
	default:
		return fail(contract.InvalidRequest, "unknown command")
	}
	fs := flag.NewFlagSet("yesi", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	host := fs.String("host", os.Getenv("YESI_HOST"), "SSH alias")
	socket := fs.String("socket", "", "Unix socket")
	fs.BoolVar(&jsonMode, "json", jsonMode, "JSON output")
	env := fs.String("env", "", "environment")
	commit := fs.String("commit", "", "commit")
	timeout := fs.Duration("timeout", 10*time.Minute, "wait timeout")
	build := fs.Bool("build-now", false, "build now")
	follow := fs.Bool("follow", false, "follow logs")
	// flag accepts flags before positionals; reorder so documented APP-first syntax works.
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			name := strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-")
			if !strings.Contains(a, "=") && (name == "host" || name == "socket" || name == "env" || name == "commit" || name == "timeout") {
				i++
				if i >= len(args) {
					return fail(contract.InvalidRequest, "missing flag value")
				}
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	if fs.Parse(flags) != nil || len(pos) > 1 {
		return fail(contract.InvalidRequest, "invalid arguments")
	}
	if len(pos) == 1 {
		req.App = pos[0]
	}
	req.Env = contract.Environment(*env)
	req.Commit = *commit
	req.BuildNow = *build
	if req.Verb == contract.WaitBuild || req.Verb == contract.WaitReady {
		req.TimeoutMS = timeout.Milliseconds()
	} else if *timeout != 10*time.Minute {
		return fail(contract.InvalidRequest, "timeout only applies to waits")
	}
	if *follow && req.Verb != contract.Logs {
		return fail(contract.InvalidRequest, "follow only applies to logs")
	}
	if req.Verb == contract.Enroll || req.App == "" {
		repo, e := inferRepo()
		if e != nil {
			return fail(contract.InvalidRequest, "cannot infer a unique GitHub repository; specify an app where supported")
		}
		req.Repo = repo
	}
	if p := req.Validate(); p != nil {
		return fail(p.Reason, p.Message)
	}
	if *socket == "" && (*host == "" || strings.HasPrefix(*host, "-") || strings.ContainsAny(*host, " \t\r\n")) {
		return fail(contract.InvalidRequest, "set --host or YESI_HOST, or use --socket")
	}
	hostExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "host" {
			hostExplicit = true
		}
	})
	if *socket != "" && hostExplicit {
		return fail(contract.InvalidRequest, "choose either --host or --socket")
	}
	for {
		deadline := 30 * time.Second
		if req.TimeoutMS > 0 {
			deadline = time.Duration(req.TimeoutMS)*time.Millisecond + 30*time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		reply, e := exchange(ctx, *socket, *host, req)
		cancel()
		if e != nil {
			return fail(contract.TransportError, "control transport failed")
		}
		if jsonMode {
			output(out, reply)
		} else if !reply.OK {
			fmt.Fprintln(errout, string(reply.Problem.Reason)+": "+reply.Problem.Message)
		} else {
			output(out, reply)
		}
		if !reply.OK {
			return code(reply.Problem.Reason)
		}
		if !*follow {
			return 0
		}
		for _, l := range reply.Logs {
			if l.Sequence > req.AfterLog {
				req.AfterLog = l.Sequence
			}
		}
		time.Sleep(time.Second)
	}
}
func exchange(ctx context.Context, socket, host string, req contract.Request) (contract.Reply, error) {
	var reply contract.Reply
	b, _ := json.Marshal(req)
	b = append(b, '\n')
	var data []byte
	var err error
	if socket != "" {
		var c net.Conn
		c, err = (&net.Dialer{}).DialContext(ctx, "unix", socket)
		if err != nil {
			return reply, err
		}
		defer c.Close()
		if deadline, ok := ctx.Deadline(); ok {
			c.SetDeadline(deadline)
		}
		if _, err = c.Write(b); err != nil {
			return reply, err
		}
		if u, ok := c.(*net.UnixConn); ok {
			if err = u.CloseWrite(); err != nil {
				return reply, err
			}
		}
		data, err = io.ReadAll(io.LimitReader(c, contract.MaxReplyBytes+1))
	} else {
		cmd := exec.CommandContext(ctx, "ssh", host, "yesi-control")
		cmd.Stdin = bytes.NewReader(b)
		var buf bytes.Buffer
		cmd.Stdout = &limitedWriter{w: &buf, limit: contract.MaxReplyBytes}
		err = cmd.Run()
		data = buf.Bytes()
	}
	if err != nil {
		return reply, err
	}
	if err = transport.Decode(bytes.NewReader(data), contract.MaxReplyBytes, &reply); err != nil {
		return reply, err
	}
	if reply.Version != contract.ProtocolVersion || (reply.OK && reply.Problem != nil) || (!reply.OK && (reply.Problem == nil || reply.Problem.Reason == "")) {
		return reply, fmt.Errorf("invalid reply")
	}
	return reply, nil
}

type limitedWriter struct {
	w     io.Writer
	limit int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		return 0, fmt.Errorf("reply too large")
	}
	n, e := w.w.Write(p)
	w.limit -= n
	return n, e
}
func inferRepo() (string, error) {
	cmd := exec.Command("git", "remote", "-v")
	b, e := cmd.Output()
	if e != nil {
		return "", e
	}
	repos := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "(fetch)" {
			continue
		}
		s := f[1]
		var path string
		if strings.HasPrefix(s, "git@github.com:") {
			path = strings.TrimPrefix(s, "git@github.com:")
		} else if u, e := url.Parse(s); e == nil && (u.Scheme == "https" || u.Scheme == "ssh") && strings.EqualFold(u.Host, "github.com") && (u.User == nil || (u.Scheme == "ssh" && u.User.String() == "git")) {
			path = strings.TrimPrefix(u.Path, "/")
		}
		path = strings.TrimSuffix(path, ".git")
		if contract.ValidRepoName(path) {
			repos[strings.ToLower(path)] = true
		}
	}
	if len(repos) != 1 {
		return "", fmt.Errorf("ambiguous repository")
	}
	for s := range repos {
		return s, nil
	}
	panic("unreachable")
}
