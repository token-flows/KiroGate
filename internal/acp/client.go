// Package acp runs isolated Kiro CLI V3 sessions. Exact continuations may use
// the live process or restore the session through the CLI's own store.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"kiroacp/internal/accounts"
)

// DefaultModel keeps the model that Kiro selected for this account.
const DefaultModel = "kiro-default"

type Client struct {
	Binary   string
	Accounts *accounts.Store
	Pool     *Pool
}

func (c Client) Models(ctx context.Context) ([]string, error) {
	p, err := c.start(ctx)
	if err != nil {
		return nil, err
	}
	defer p.close()
	unbind := p.bind(ctx)
	defer unbind()
	cfg, err := c.initialize(ctx, p, Request{})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	_, values := cfg.values("model")
	return append([]string{DefaultModel}, values...), nil
}

func (c Client) Chat(ctx context.Context, req Request, emit func(string) error) (Result, error) {
	// Only an exact, exclusively consumed continuation has a live ticket.
	// Never retry a prompt after a possible write, even if no output arrived.
	if req.KeepAlive && req.Resume.ID != "" && len(req.Delta) != 0 {
		if p := c.Pool.take(req.Resume.live); p != nil {
			if !p.exited() && p.sessionID == req.Resume.ID {
				p.accessToken = c.Accounts.Session(ctx)
				result, err := c.runTurn(ctx, p, true, req, emit)
				if !errors.Is(err, errNoPromptWritten) {
					return result, err
				}
			} else {
				p.close()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	p, err := c.start(ctx)
	if err != nil {
		return Result{}, err
	}
	return c.runTurn(ctx, p, false, req, emit)
}

func (c Client) runTurn(ctx context.Context, p *process, warm bool, req Request, emit func(string) error) (result Result, err error) {
	unbind := p.bind(ctx)
	defer func() {
		active := unbind()
		if err != nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		// Never keep a previous turn, auth callback or request context alive.
		p.turn, p.accessToken = nil, nil
		if p.bridge != nil {
			clear(p.bridge.inputs)
		}
		if active && ctx.Err() == nil && err == nil && req.KeepAlive && p.canLoad && result.StopReason == "end_turn" && !p.exited() {
			result.Session.live = c.Pool.park(p)
			if result.Session.live != nil {
				return
			}
		}
		p.close()
	}()
	p.turn = &result
	if !warm {
		cfg, err := c.initialize(ctx, p, req)
		if err != nil {
			return result, err
		}
		p.model = req.Model
		if req.Model == DefaultModel {
			p.model, _ = cfg.values("model")
		}
		if err := p.configure(cfg, req); err != nil {
			return result, err
		}
		p.ignored = slices.Clone(result.Ignored)
		// Kiro connects to the session MCP server asynchronously on a cold start.
		if p.bridge != nil {
			select {
			case <-p.bridge.listed:
			case <-ctx.Done():
				return result, ctx.Err()
			case <-time.After(10 * time.Second):
				return result, errors.New("Kiro did not load the MCP function catalog")
			}
		}
	} else {
		result.Ignored = slices.Clone(p.ignored)
	}
	result.Model, result.Warm, result.Reused = p.model, warm, warm || p.loaded
	result.Session.Turn = 1
	if p.canLoad {
		result.Session.ID = p.sessionID
		if p.bridge != nil {
			result.Session.BridgeName = p.bridge.name
		}
	}
	prompt := req.Prompt
	if result.Reused {
		result.Session.Turn += req.Resume.Turn
		result.ReuseAge = req.ResumeAge
		prompt = req.Delta
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(result.Ignored) != 0 && req.OnIgnored != nil {
		req.OnIgnored(result.Ignored)
	}
	if req.OnSession != nil {
		req.OnSession(result.Reused)
	}
	// Do not stream a preamble when a required tool choice may still fail.
	if req.RequireTool {
		emit = nil
	}
	var response struct {
		StopReason string          `json:"stopReason"`
		Usage      json.RawMessage `json:"usage"`
	}
	err = p.call("session/prompt", object{"sessionId": p.sessionID, "prompt": prompt}, &response, emit)
	if errors.Is(err, errFunctionCall) {
		result.StopReason = "tool_calls"
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.StopReason = response.StopReason
	result.readTokens(response.Usage)
	if req.RequireTool && result.StopReason != "refusal" {
		return result, ErrToolRequired
	}
	return result, nil
}

func (c Client) initialize(ctx context.Context, p *process, req Request) (sessionConfig, error) {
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
	if err := p.call("initialize", object{
		"protocolVersion": 1, "clientCapabilities": object{},
		"clientInfo": object{"name": "kiroacp", "version": "1.1.0"},
	}, &init, nil); err != nil {
		return sessionConfig{}, err
	}
	if init.ProtocolVersion != 1 {
		return sessionConfig{}, fmt.Errorf("unsupported ACP version %d", init.ProtocolVersion)
	}
	if !init.Agent.Prompt.Image && slices.ContainsFunc(req.Prompt, func(b Block) bool { return b.Type == "image" }) {
		return sessionConfig{}, ErrImages
	}
	servers := []object{}
	if len(req.Functions) > 0 {
		if !init.Agent.MCP.HTTP {
			return sessionConfig{}, ErrTools
		}
		bridge, err := startBridge(req.Functions, req.Resume.BridgeName)
		if err != nil {
			return sessionConfig{}, err
		}
		p.bridge = bridge
		servers = append(servers, bridge.config)
	}
	p.canLoad = init.Agent.LoadSession
	cfg, err := p.openSession(p.cmd.Dir, servers, req)
	if err != nil {
		return cfg, err
	}
	p.sessionID = cfg.SessionID
	if c.Accounts != nil {
		_, models := cfg.values("model")
		c.Accounts.ObserveModels(ctx, models)
	}
	return cfg, nil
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
