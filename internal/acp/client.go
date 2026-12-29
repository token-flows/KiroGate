// Package acp runs one Kiro CLI V3 process per request, optionally restoring
// a prior session through the CLI's own session store.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"kiroacp/internal/accounts"
)

// DefaultModel keeps the model that Kiro selected for this account.
const DefaultModel = "kiro-default"

type Client struct {
	Binary   string
	Accounts *accounts.Store
}

func (c Client) Models(ctx context.Context) ([]string, error) {
	var models []string
	err := c.withSession(ctx, Request{}, func(_ *rpc, cfg sessionConfig) error {
		_, values := cfg.values("model")
		models = append([]string{DefaultModel}, values...)
		return nil
	})
	return models, err
}

func (c Client) Chat(ctx context.Context, req Request, emit func(string) error) (Result, error) {
	var result Result
	err := c.withSession(ctx, req, func(r *rpc, cfg sessionConfig) error {
		r.turn = &result
		if r.canLoad {
			result.Session.ID = r.sessionID
			if r.bridge != nil {
				result.Session.bridgeName = r.bridge.name
			}
		}
		result.Reused = r.loaded
		result.Model = req.Model
		if req.Model == DefaultModel {
			result.Model, _ = cfg.values("model")
		}
		if err := r.configure(cfg, req); err != nil {
			return err
		}
		// Kiro can connect to session MCP servers asynchronously. Avoid racing
		// the first prompt against catalog discovery on a cold start.
		if r.bridge != nil {
			select {
			case <-r.bridge.listed:
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
				return errors.New("Kiro did not load the MCP function catalog")
			}
		}
		if len(result.Ignored) != 0 && req.OnIgnored != nil {
			req.OnIgnored(result.Ignored)
		}
		var response struct {
			StopReason string          `json:"stopReason"`
			Usage      json.RawMessage `json:"usage"`
		}
		// Do not stream a textual preamble when the caller requires a function.
		// A failed tool choice must still be able to return an HTTP error.
		if req.RequireTool {
			emit = nil
		}
		prompt := req.Prompt
		if r.loaded {
			prompt = req.Delta
		}
		if req.OnSession != nil {
			req.OnSession(r.loaded)
		}
		err := r.call("session/prompt", object{"sessionId": r.sessionID, "prompt": prompt}, &response, emit)
		if errors.Is(err, errFunctionCall) {
			result.StopReason = "tool_calls"
			return nil
		}
		if err != nil {
			return err
		}
		result.StopReason = response.StopReason
		result.readTokens(response.Usage)
		if req.RequireTool && result.StopReason != "refusal" {
			return ErrToolRequired
		}
		return nil
	})
	return result, err
}

func (c Client) withSession(ctx context.Context, req Request, fn func(*rpc, sessionConfig) error) (err error) {
	// Cancelling the process interrupts pipe I/O. Report the context error instead
	// of exposing the resulting closed-pipe error to callers.
	defer func() {
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	dir, err := os.MkdirTemp("", "kiroacp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, c.Binary, "acp", "--agent-engine=v3", "--workspace-trust=untrusted")
	cmd.Dir = dir
	accessToken := c.Accounts.Session(ctx)
	if accessToken != nil {
		cmd.Args = append(cmd.Args, "--auth-method=client")
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "KIRO_API_KEY=") })
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	// Wake a blocked Scan on cancellation so cleanup can send session/cancel.
	// WaitDelay also bounds a blocked pipe write to an unresponsive CLI.
	cmd.Cancel = stdout.Close
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Kiro CLI: %w", err)
	}
	r := &rpc{in: json.NewEncoder(stdin), out: bufio.NewScanner(stdout), accessToken: accessToken}
	// A user_message_chunk may echo a Base64 image supplied with the prompt.
	r.out.Buffer(make([]byte, 64<<10), 32<<20)
	defer func() {
		kill := time.AfterFunc(time.Second, func() { _ = cmd.Process.Kill() })
		defer kill.Stop()
		if r.promptPending {
			_ = r.in.Encode(object{"jsonrpc": "2.0", "method": "session/cancel", "params": object{"sessionId": r.sessionID}})
		}
		_ = stdin.Close()
		_ = stdout.Close()
		_ = cmd.Wait()
	}()

	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
		Agent           struct {
			LoadSession bool `json:"loadSession"`
			Prompt      struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
			MCP struct {
				HTTP bool `json:"http"`
			} `json:"mcpCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := r.call("initialize", object{
		"protocolVersion": 1, "clientCapabilities": object{},
		"clientInfo": object{"name": "kiroacp", "version": "1.1.0"},
	}, &init, nil); err != nil {
		return err
	}
	if init.ProtocolVersion != 1 {
		return fmt.Errorf("unsupported ACP version %d", init.ProtocolVersion)
	}
	if !init.Agent.Prompt.Image && slices.ContainsFunc(req.Prompt, func(b Block) bool { return b.Type == "image" }) {
		return ErrImages
	}
	servers := []object{}
	if len(req.Functions) > 0 {
		if !init.Agent.MCP.HTTP {
			return ErrTools
		}
		bridge, err := startBridge(req.Functions, req.Resume.bridgeName)
		if err != nil {
			return err
		}
		defer bridge.close()
		r.bridge = bridge
		servers = append(servers, bridge.config)
	}
	r.canLoad = init.Agent.LoadSession
	cfg, err := r.openSession(dir, servers, req)
	if err != nil {
		return err
	}
	r.sessionID = cfg.SessionID
	if c.Accounts != nil {
		_, models := cfg.values("model")
		c.Accounts.ObserveModels(ctx, models)
	}
	return fn(r, cfg)
}

func (r *rpc) openSession(dir string, servers []object, req Request) (sessionConfig, error) {
	var cfg sessionConfig
	if r.canLoad && req.Resume.ID != "" && len(req.Delta) > 0 {
		// Kiro replays old messages and metering during load. No prompt is
		// pending yet, so rpc.handle ignores these even without a replay flag.
		err := r.call("session/load", object{"sessionId": req.Resume.ID, "cwd": dir, "mcpServers": servers}, &cfg, nil)
		switch {
		case err == nil:
			// V3 omits sessionId from a successful load response.
			if cfg.SessionID != "" && cfg.SessionID != req.Resume.ID {
				return cfg, errors.New("unexpected ACP sessionId on load")
			}
			cfg.SessionID = req.Resume.ID
			r.loaded = true
			return cfg, nil
		case !errors.Is(err, errLoadRejected):
			return cfg, err
		}
	}
	// No cached handle, unsupported load or a rejected (e.g. expired) ID.
	// The complete transcript is still available; never retry a sent prompt.
	if err := r.call("session/new", object{"cwd": dir, "mcpServers": servers}, &cfg, nil); err != nil {
		return cfg, err
	}
	if cfg.SessionID == "" {
		return cfg, errors.New("missing ACP sessionId")
	}
	return cfg, nil
}
