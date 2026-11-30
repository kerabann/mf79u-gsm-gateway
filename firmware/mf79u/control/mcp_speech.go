package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpTurn struct {
	Sequence int    `json:"sequence"`
	Text     string `json:"text"`
}
type listenArgs struct {
	CallID      string `json:"callId"`
	After       int    `json:"after,omitempty" jsonschema:"Last received transcript sequence, initially zero."`
	WaitSeconds int    `json:"waitSeconds,omitempty" jsonschema:"Long poll from 0 to 20 seconds."`
}
type heardResult struct {
	Status mcpCallStatus `json:"status"`
	Turns  []mcpTurn     `json:"turns"`
}
type sayArgs struct {
	CallID   string `json:"callId"`
	Sequence int    `json:"sequence" jsonschema:"Start at 1, increment per new phrase, reuse the same value for a retry."`
	Text     string `json:"text" jsonschema:"Short phrase to speak naturally to the recipient."`
}

func (call *mcpCall) notify() { close(call.changed); call.changed = make(chan struct{}) }

func (c *mcpCalls) listen(ctx context.Context, args listenArgs) (heardResult, error) {
	if args.After < 0 || args.WaitSeconds < 0 || args.WaitSeconds > 20 {
		return heardResult{}, errors.New("Invalid transcript cursor or waitSeconds")
	}
	deadline := time.NewTimer(time.Duration(args.WaitSeconds) * time.Second)
	defer deadline.Stop()
	for {
		c.mu.Lock()
		if err := c.loadLocked(); err != nil {
			c.mu.Unlock()
			return heardResult{}, err
		}
		status, err := c.statusLocked(args.CallID)
		if err != nil {
			c.mu.Unlock()
			return heardResult{}, err
		}
		out := heardResult{Status: status, Turns: []mcpTurn{}}
		call := c.recent[args.CallID]
		if call == nil {
			c.mu.Unlock()
			return out, nil
		}
		for _, turn := range call.turns {
			if turn.Sequence > args.After {
				out.Turns = append(out.Turns, turn)
			}
		}
		changed := call.changed
		c.mu.Unlock()
		if status.Finished || len(out.Turns) > 0 || args.WaitSeconds == 0 {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return heardResult{}, ctx.Err()
		case <-changed:
		case <-deadline.C:
			args.WaitSeconds = 0
		}
	}
}

func (c *mcpCalls) say(args sayArgs) (mcpCallStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call := c.active
	text := strings.TrimSpace(args.Text)
	if text == "" || len(text) > 800 || args.Sequence < 1 {
		return mcpCallStatus{}, errors.New("Supply a short phrase and a positive sequence")
	}
	if call == nil || call.status.CallID != args.CallID || call.status.State != "connected" || !call.status.Interactive {
		return mcpCallStatus{}, errors.New("An interactive speech worker and a connected call are required")
	}
	if args.Sequence == call.lastSequence && text == call.lastText {
		return call.status, nil
	}
	if args.Sequence != call.lastSequence+1 {
		return mcpCallStatus{}, errors.New("Conflicting or out-of-order utterance sequence")
	}
	select {
	case call.speech <- mediaEvent{Type: "voice.speak", Text: text}:
		call.lastSequence, call.lastText = args.Sequence, text
	default:
		return mcpCallStatus{}, errors.New("The previous speech request is still queued")
	}
	return call.status, nil
}

func (c *mcpCalls) addSpeechTools(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{Name: "call_listen", Description: "Read recent recipient speech from a paired speech worker and the current call state. Continue listening and responding until the task ends. Preserve the sequence cursor.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(ctx context.Context, _ *mcp.CallToolRequest, args listenArgs) (*mcp.CallToolResult, heardResult, error) {
		out, err := c.listen(ctx, args)
		return nil, out, err
	})
	mcp.AddTool(s, &mcp.Tool{Name: "call_say", Description: "Speak a short reply through the interactive speech worker on an answered call. The calling model controls the conversation. Use only commitments authorized by the user."}, func(_ context.Context, _ *mcp.CallToolRequest, args sayArgs) (*mcp.CallToolResult, mcpCallStatus, error) {
		out, err := c.say(args)
		return nil, out, err
	})
}
