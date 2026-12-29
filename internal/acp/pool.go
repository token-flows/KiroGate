package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// The API consumes a transcript match before passing us this single-use ticket.
// An expired ticket holds no reference to the process, credentials or tool catalog.
type lease struct{ issued time.Time }

type idleProcess struct {
	proc  *process
	timer *time.Timer
}

// Pool bounds idle processes; active processes are bounded by HTTP admission.
// While checked out, only the calling goroutine owns the process and its RPC.
type Pool struct {
	mu    sync.Mutex
	limit int
	ttl   time.Duration
	idle  map[*lease]idleProcess
}

func NewPool(limit int, ttl time.Duration) *Pool {
	return &Pool{limit: limit, ttl: ttl, idle: make(map[*lease]idleProcess)}
}

func (pool *Pool) take(ticket *lease) *process {
	if pool == nil || ticket == nil {
		return nil
	}
	pool.mu.Lock()
	item, ok := pool.idle[ticket]
	if ok {
		delete(pool.idle, ticket)
		item.timer.Stop()
	}
	pool.mu.Unlock()
	return item.proc
}

func (pool *Pool) park(p *process) *lease {
	if pool == nil {
		return nil
	}
	pool.mu.Lock()
	if pool.idle == nil || pool.limit <= 0 || pool.ttl <= 0 {
		pool.mu.Unlock()
		return nil
	}
	var evicted *process
	if len(pool.idle) >= pool.limit {
		var oldest *lease
		for ticket := range pool.idle {
			if oldest == nil || ticket.issued.Before(oldest.issued) {
				oldest = ticket
			}
		}
		item := pool.idle[oldest]
		delete(pool.idle, oldest)
		item.timer.Stop()
		evicted = item.proc
	}
	ticket := &lease{time.Now()}
	timer := time.AfterFunc(pool.ttl, func() {
		if expired := pool.take(ticket); expired != nil {
			expired.close()
		}
	})
	pool.idle[ticket] = idleProcess{p, timer}
	pool.mu.Unlock()
	if evicted != nil {
		evicted.close()
	}
	return ticket
}

// Close drains idle children and prevents in-flight requests from parking again.
func (pool *Pool) Close() {
	pool.mu.Lock()
	idle := pool.idle
	pool.idle = nil
	pool.mu.Unlock()
	var wg sync.WaitGroup
	for _, item := range idle {
		item.timer.Stop()
		wg.Add(1)
		go func() { defer wg.Done(); item.proc.close() }()
	}
	wg.Wait()
}

type process struct {
	rpc
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stdout  *os.File
	done    chan struct{}
	model   string
	ignored []string
}

func (c Client) start(ctx context.Context) (*process, error) {
	dir, err := os.MkdirTemp("", "kiroacp-")
	if err != nil {
		return nil, err
	}
	// A process can outlive its first HTTP request. Cancellation is attached
	// to each individual checkout, never to the lifetime of the first caller.
	cmd := exec.Command(c.Binary, "acp", "--agent-engine=v3", "--workspace-trust=untrusted")
	cmd.Dir = dir
	accessToken := c.Accounts.Session(ctx)
	if accessToken != nil {
		cmd.Args = append(cmd.Args, "--auth-method=client")
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "KIRO_API_KEY=") })
	}
	// Own the stdout pipe so Wait can reap idle exits without closing a reader
	// that is still draining the last response.
	out, childOut, err := os.Pipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	defer childOut.Close()
	cmd.Stdout = childOut
	in, err := cmd.StdinPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		if in != nil {
			in.Close()
		}
		out.Close()
		os.RemoveAll(dir)
		return nil, fmt.Errorf("start Kiro CLI: %w", err)
	}
	p := &process{cmd: cmd, stdin: in, stdout: out, done: make(chan struct{})}
	p.in = in
	p.out = bufio.NewScanner(out)
	p.out.Buffer(make([]byte, 64<<10), 32<<20)
	p.accessToken = accessToken
	go func() { _ = cmd.Wait(); close(p.done) }()
	return p, nil
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Closing the reader wakes a blocked Scan so normal cleanup can send cancel.
// A hard stop also bounds a blocked writer to an unresponsive CLI.
func (p *process) bind(ctx context.Context) func() bool {
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = p.stdout.Close()
		close(finished)
		select {
		case <-p.done:
		case <-time.After(time.Second):
			_ = p.cmd.Process.Kill()
		}
	})
	return func() bool {
		if stop() {
			return true
		}
		<-finished
		return false
	}
}

func (p *process) close() {
	kill := time.AfterFunc(time.Second, func() { _ = p.cmd.Process.Kill() })
	defer kill.Stop()
	if p.promptPending {
		_ = json.NewEncoder(p.in).Encode(object{"jsonrpc": "2.0", "method": "session/cancel", "params": object{"sessionId": p.sessionID}})
	}
	_ = p.stdin.Close()
	_ = p.stdout.Close()
	if p.bridge != nil {
		_ = p.bridge.close()
	}
	<-p.done
	_ = os.RemoveAll(p.cmd.Dir)
}
