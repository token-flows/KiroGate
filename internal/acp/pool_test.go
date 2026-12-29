package acp

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func pooledClient(t *testing.T, ttl time.Duration) (Client, context.Context) {
	t.Helper()
	c, ctx := testClient(t)
	t.Setenv("KIRO_TEST_LOAD", "yes")
	c.Pool = NewPool(1, ttl)
	t.Cleanup(c.Pool.Close)
	return c, ctx
}

func nextRequest(previous Session, text string) Request {
	r := textRequest("other", "full history")
	r.KeepAlive, r.Resume = true, previous
	r.Delta = []Block{Text(text)}
	r.Sampling = map[string]float64{"top_p": 0.4}
	return r
}

func parked(t *testing.T, c Client, s Session) *process {
	t.Helper()
	c.Pool.mu.Lock()
	defer c.Pool.mu.Unlock()
	p := c.Pool.idle[s.live].proc
	if p == nil || p.turn != nil || p.accessToken != nil || p.promptPending {
		t.Fatal("missing worker or retained turn")
	}
	return p
}

func TestWarmTurnsAndProcessRecovery(t *testing.T) {
	client, ctx := pooledClient(t, time.Minute)
	var session Session
	var original *process
	for i := 1; i <= 5; i++ {
		requestCtx, cancel := context.WithCancel(ctx)
		var answer strings.Builder
		var ignored string
		req := nextRequest(session, "delta")
		req.OnIgnored = func(names []string) { ignored = strings.Join(names, ",") }
		result, err := client.Chat(requestCtx, req, func(text string) error { answer.WriteString(text); return nil })
		cancel() // the completed HTTP request must not cancel a parked process
		if err != nil || result.Session.Turn != i || result.Warm != (i == 2 || i == 3 || i == 5) || result.Reused != (i != 1) || ignored != "top_p" || result.Credits == nil || *result.Credits != 0.75 {
			t.Fatalf("turn %d: %+v %v", i, result, err)
		}
		if i == 1 && answer.String() != "other:full history" || i > 1 && (answer.String() != "other:delta" || session.ID != result.Session.ID) {
			t.Fatal("wrong context or prompt", answer.String())
		}
		session = result.Session
		p := parked(t, client, session)
		if i == 1 {
			original = p
		}
		if (p == original) != (i <= 3) {
			t.Fatal("unexpected process replacement")
		}
		if i == 3 {
			if err := p.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-p.done:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	// A crash after a successful prompt write must not start another request.
	if _, err := client.Chat(ctx, nextRequest(session, "__drop__"), nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("unexpected retry or error: %v", err)
	}
}

func TestPoolEvictionAndExpiry(t *testing.T) {
	client, ctx := pooledClient(t, time.Minute)
	first, err := client.Chat(ctx, nextRequest(Session{}, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := parked(t, client, first.Session)
	other, err := client.Chat(ctx, nextRequest(Session{}, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !p.exited() || first.Session.ID == other.Session.ID {
		t.Fatal("oldest process not evicted")
	}
	if _, err := os.Stat(p.cmd.Dir); !os.IsNotExist(err) {
		t.Fatal("workspace leaked")
	}
	resumed, err := client.Chat(ctx, nextRequest(first.Session, "next"), nil)
	if err != nil || !resumed.Reused || resumed.Warm || resumed.Session.ID != first.Session.ID {
		t.Fatalf("evicted session: %+v %v", resumed, err)
	}
	client.Pool.Close()
	client.Pool = NewPool(1, 100*time.Millisecond)
	defer client.Pool.Close()
	r, err := client.Chat(ctx, nextRequest(Session{}, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	p = parked(t, client, r.Session)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle process did not expire")
	}
	if client.Pool.take(r.Session.live) != nil {
		t.Fatal("stale ticket survived expiry")
	}
}

func TestCancelWarmTurn(t *testing.T) {
	client, ctx := pooledClient(t, time.Minute)
	first, err := client.Chat(ctx, nextRequest(Session{}, ""), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := parked(t, client, first.Session)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = client.Chat(ctx, nextRequest(first.Session, "__wait__"), func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || !p.exited() {
		t.Fatal("cancelled process reused", err)
	}
}

type failingWriter int

func (w failingWriter) Write([]byte) (int, error) { return int(w), io.ErrClosedPipe }

func TestOnlyEmptyPromptWriteMayRetry(t *testing.T) {
	for _, n := range []int{0, 1} {
		r := rpc{in: failingWriter(n)}
		err := r.call("session/prompt", object{}, nil, nil)
		if errors.Is(err, errNoPromptWritten) != (n == 0) {
			t.Fatal(n, err)
		}
	}
}
