package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	mcpDestination = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	mcpRequestID   = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,80}$`)
)

type mcpCallArgs struct {
	RequestID string `json:"requestId" jsonschema:"Unique random ID for this one authorized attempt. Reuse exactly this ID if the tool request is retried."`
	Number    string `json:"number" jsonschema:"Known destination phone number with country code, in +E.164 format. Ask for it if unknown."`
	Task      string `json:"task" jsonschema:"What to accomplish, relevant dates and timezone, caller name if needed, and exactly what the user authorized you to agree to. Do not include passwords or payment data."`
	Greeting  string `json:"greeting,omitempty" jsonschema:"First sentence for a text-driven speech worker to say when answered. Identify yourself as an assistant calling on behalf of the user."`
	Voice     string `json:"voice,omitempty" jsonschema:"Optional required voice ID, for example meridian for a masculine OpenAI Live voice. The worker must confirm it before dialing."`
	VoiceMode string `json:"voiceMode,omitempty" jsonschema:"Use worker for a paired voice assistant, or client to attach your own duplex PCM WebSocket. Defaults to worker when paired and client otherwise."`
	Language  string `json:"language,omitempty" jsonschema:"Language for the conversation, e.g. Russian or Greek."`
}

type mcpStatusArgs struct {
	CallID      string `json:"callId" jsonschema:"Call ID returned by call_start."`
	WaitSeconds int    `json:"waitSeconds,omitempty" jsonschema:"Wait up to 20 seconds for a terminal result. Poll again if the call is still in progress."`
}

type mcpCallID struct {
	CallID string `json:"callId"`
}

type mcpCallStatus struct {
	Interactive bool   `json:"interactive,omitempty"`
	CallID      string `json:"callId"`
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
	Summary     string `json:"summary,omitempty"`
	AudioPath   string `json:"audioPath,omitempty"`
	VoiceMode   string `json:"voiceMode,omitempty"`
	Finished    bool   `json:"finished"`
}

type mcpReceipt struct {
	ID, RequestHash, Fingerprint string
}

type mcpCall struct {
	status       mcpCallStatus
	cancel       context.CancelFunc
	done         chan struct{}
	media        chan *websocket.Conn
	claimed      bool
	changed      chan struct{}
	speech       chan mediaEvent
	turns        []mcpTurn
	lastSequence int
	lastText     string
}

type mcpCalls struct {
	mu       sync.Mutex
	path     string
	run      func(context.Context, mcpConfig, mcpCallArgs, func(string)) mcpCallStatus
	loaded   bool
	receipts []mcpReceipt
	recent   map[string]*mcpCall
	active   *mcpCall
	pending  chan struct{}
}

func (c *mcpCalls) loadLocked() error {
	if c.loaded {
		return nil
	}
	raw, err := os.ReadFile(c.path)
	if err != nil && !os.IsNotExist(err) {
		return errors.New("Call receipt storage is unavailable")
	}
	if err == nil && (len(raw) > 20000 || json.Unmarshal(raw, &c.receipts) != nil || len(c.receipts) > 32) {
		return errors.New("Call receipt storage is invalid")
	}
	c.recent = make(map[string]*mcpCall)
	c.loaded = true
	return nil
}

func (c *mcpCalls) statusLocked(id string) (mcpCallStatus, error) {
	if record := c.recent[id]; record != nil {
		return record.status, nil
	}
	for _, receipt := range c.receipts {
		if receipt.ID == id {
			return mcpCallStatus{CallID: id, State: "unknown", Reason: "control_restarted", Finished: true}, nil
		}
	}
	return mcpCallStatus{}, errors.New("Unknown call ID")
}

func (c *mcpCalls) start(cfg mcpConfig, args mcpCallArgs) (mcpCallStatus, error) {
	args.Task, args.Language = strings.TrimSpace(args.Task), strings.TrimSpace(args.Language)
	if !mcpDestination.MatchString(args.Number) || !mcpRequestID.MatchString(args.RequestID) ||
		len(args.Voice) > 64 || strings.ContainsRune(args.Voice, 0) || len(args.Greeting) > 500 || args.Task == "" || len(args.Task) > 2400 || len(args.Language) > 64 || strings.ContainsRune(args.Task+args.Language, 0) {
		return mcpCallStatus{}, errors.New("Supply an international number, a unique requestId and a bounded task")
	}
	mode := args.VoiceMode
	if mode == "" {
		if cfg.WorkerToken != "" {
			mode = "worker"
		} else {
			mode = "client"
		}
	}
	if (mode != "client" && mode != "worker") || (mode == "worker" && cfg.WorkerToken == "") {
		return mcpCallStatus{}, errors.New("Select an available voiceMode")
	}
	data, _ := json.Marshal(args)
	mac := hmac.New(sha256.New, []byte(cfg.CallToken))
	mac.Write(data)
	fingerprint := hex.EncodeToString(mac.Sum(nil))
	requestHash := fmtMCPID(args.RequestID)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.loadLocked(); err != nil {
		return mcpCallStatus{}, err
	}
	for _, receipt := range c.receipts {
		if receipt.RequestHash == requestHash {
			if receipt.Fingerprint != fingerprint {
				return mcpCallStatus{}, errors.New("This requestId already belongs to a different call")
			}
			return c.statusLocked(receipt.ID)
		}
	}
	if c.active != nil || gatewayBusy() {
		return mcpCallStatus{}, errors.New("The modem is busy")
	}
	call := &mcpCall{status: mcpCallStatus{CallID: random(), State: "awaiting_audio", VoiceMode: mode}, done: make(chan struct{}), media: make(chan *websocket.Conn)}
	if mode == "client" {
		call.status.AudioPath = "/mcp/audio/" + call.status.CallID
	}
	call.changed = make(chan struct{})
	call.speech = make(chan mediaEvent, 1)
	cfg.media = call.media
	cfg.speech = call.speech
	cfg.interactive = func() { c.mu.Lock(); defer c.mu.Unlock(); call.status.Interactive = true; call.notify() }
	cfg.heard = func(text string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		next := 1
		if n := len(call.turns); n > 0 {
			next = call.turns[n-1].Sequence + 1
		}
		call.turns = append(call.turns, mcpTurn{next, text})
		if len(call.turns) > 16 {
			call.turns = call.turns[1:]
		}
		call.notify()
	}
	receipts := append(append([]mcpReceipt(nil), c.receipts...), mcpReceipt{call.status.CallID, requestHash, fingerprint})
	var evicted string
	if len(receipts) > 32 {
		evicted, receipts = receipts[0].ID, receipts[1:]
	}
	journal, _ := json.Marshal(receipts)
	if err := atomicFile(c.path, journal, 0600); err != nil {
		return mcpCallStatus{}, errors.New("Could not reserve the call request")
	}
	c.receipts = receipts
	delete(c.recent, evicted)
	ctx, cancel := context.WithCancel(context.Background())
	call.cancel = cancel
	c.active = call
	if mode == "worker" && c.pending != nil {
		close(c.pending)
		c.pending = nil
	}
	c.recent[call.status.CallID] = call
	go c.execute(ctx, cfg, args, call)
	return call.status, nil
}

func fmtMCPID(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

func (c *mcpCalls) execute(ctx context.Context, cfg mcpConfig, args mcpCallArgs, call *mcpCall) {
	defer call.cancel()
	result := c.run(ctx, cfg, args, func(state string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if ctx.Err() == nil {
			call.status.State = state
			call.notify()
		}
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	result.CallID, result.Finished = call.status.CallID, true
	result.Interactive = call.status.Interactive
	result.VoiceMode = call.status.VoiceMode
	call.status = result
	call.notify()
	c.active = nil
	close(call.done)
}

func (c *mcpCalls) status(ctx context.Context, args mcpStatusArgs) (mcpCallStatus, error) {
	c.mu.Lock()
	if err := c.loadLocked(); err != nil {
		c.mu.Unlock()
		return mcpCallStatus{}, err
	}
	status, err := c.statusLocked(args.CallID)
	if err != nil || status.Finished || args.WaitSeconds == 0 {
		c.mu.Unlock()
		return status, err
	}
	done := c.active.done
	c.mu.Unlock()

	wait := time.NewTimer(time.Duration(args.WaitSeconds) * time.Second)
	defer wait.Stop()
	select {
	case <-done:
	case <-wait.C:
	case <-ctx.Done():
		return mcpCallStatus{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked(args.CallID)
}

func (c *mcpCalls) hangup(id string) (mcpCallStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.loadLocked(); err != nil {
		return mcpCallStatus{}, err
	}
	status, err := c.statusLocked(id)
	if err != nil || status.Finished {
		return status, err
	}
	c.active.cancel()
	c.active.status.State = "clearing"
	return c.active.status, nil
}

func (c *mcpCalls) addTools(s *mcp.Server) {
	c.addSpeechTools(s)
	mcp.AddTool(s, &mcp.Tool{Name: "call_start", Description: "Place one outbound telephone call using the MF79U SIM. With the bundled speech worker, provide a greeting and conduct the conversation using call_listen and call_say. An autonomous voice worker can also handle the task. In client mode attach a duplex WebSocket to audioPath with the MCP bearer and acknowledge voice.start before the modem dials. Poll call_status for the result. Use only a destination and commitments the user authorized."},
		func(ctx context.Context, _ *mcp.CallToolRequest, args mcpCallArgs) (*mcp.CallToolResult, mcpCallStatus, error) {
			out, err := c.start(ctx.Value(mcpAccessKey{}).(mcpConfig), args)
			return nil, out, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "call_status", Description: "Read call progress and the final outcome and summary. A connected or ended call alone does not confirm a booking.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, args mcpStatusArgs) (*mcp.CallToolResult, mcpCallStatus, error) {
			if args.WaitSeconds < 0 || args.WaitSeconds > 20 {
				return nil, mcpCallStatus{}, errors.New("waitSeconds must be 0 to 20")
			}
			out, err := c.status(ctx, args)
			return nil, out, err
		})
	mcp.AddTool(s, &mcp.Tool{Name: "call_hangup", Description: "End the MCP-owned call with this ID. Does not control calls opened by other apps."},
		func(_ context.Context, _ *mcp.CallToolRequest, args mcpCallID) (*mcp.CallToolResult, mcpCallStatus, error) {
			out, err := c.hangup(args.CallID)
			return nil, out, err
		})
}
