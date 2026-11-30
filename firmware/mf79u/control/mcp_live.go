package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const mcpVoiceSocket = "/dev/.mf79u-mcp-voice.sock"
const pcmFrameBytes = 640

// A worker polls from its own network. Only its separate credential can
// discover pending work. Each WebSocket belongs to exactly one reserved call.
func (c *mcpCalls) serveMedia(w http.ResponseWriter, r *http.Request, worker bool) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/mcp/audio/")
	if id == "next" {
		if !worker {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		wait := time.NewTimer(12 * time.Second)
		defer wait.Stop()
		for {
			c.mu.Lock()
			call := c.active
			if call != nil && call.status.State == "awaiting_audio" && call.status.VoiceMode == "worker" && !call.claimed {
				path := "/mcp/audio/" + call.status.CallID
				c.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"audioPath": path})
				return
			}
			if c.pending == nil {
				c.pending = make(chan struct{})
			}
			pending := c.pending
			c.mu.Unlock()
			select {
			case <-pending:
			case <-wait.C:
				w.WriteHeader(http.StatusNoContent)
				return
			case <-r.Context().Done():
				return
			}
		}
	}
	c.mu.Lock()
	call := c.active
	if call == nil || id != call.status.CallID || worker != (call.status.VoiceMode == "worker") {
		c.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if call.claimed || call.status.State != "awaiting_audio" {
		c.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	call.claimed = true
	c.mu.Unlock()
	upgrader := websocket.Upgrader{ReadBufferSize: 1024, WriteBufferSize: 1024}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		c.mu.Lock()
		call.claimed = false
		c.mu.Unlock()
		return
	}
	select {
	case call.media <- ws:
	case <-call.done:
		ws.Close()
	}
}

type mediaEvent struct {
	Voice            string `json:"voice,omitempty"`
	FinalizeOnHangup bool   `json:"finalizeOnHangup,omitempty"`
	Interactive      bool   `json:"interactive,omitempty"`
	Text             string `json:"text,omitempty"`
	Type             string `json:"type"`
	Outcome          string `json:"outcome,omitempty"`
	Summary          string `json:"summary,omitempty"`
}

func runMCPCall(ctx context.Context, cfg mcpConfig, args mcpCallArgs, progress func(string)) mcpCallStatus {
	return bridgeMCPCall(ctx, cfg, args, progress, mcpVoiceSocket)
}

func bridgeMCPCall(ctx context.Context, cfg mcpConfig, args mcpCallArgs, progress func(string), socket string) mcpCallStatus {
	var ws *websocket.Conn
	select {
	case ws = <-cfg.media:
	case <-ctx.Done():
		return mcpCallStatus{State: "cancelled", Reason: "requested"}
	case <-time.After(35 * time.Second):
		return mcpCallStatus{State: "failed", Reason: "audio_attach_timeout"}
	}
	defer ws.Close()
	cancelRead := context.AfterFunc(ctx, func() { ws.Close() })
	defer cancelRead()
	ws.SetReadLimit(4096)
	write := func(event any) error {
		ws.SetWriteDeadline(time.Now().Add(2 * time.Second))
		return ws.WriteJSON(event)
	}
	ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	var ready mediaEvent
	if write(map[string]any{"type": "voice.start", "protocol": 1, "format": "s16le", "sampleRate": 16000, "channels": 1, "frameSamples": 320, "task": args.Task, "greeting": args.Greeting, "voice": args.Voice, "language": args.Language}) != nil || ws.ReadJSON(&ready) != nil || ready.Type != "voice.ready" || (args.Voice != "" && ready.Voice != args.Voice) {
		if ctx.Err() != nil {
			return mcpCallStatus{State: "cancelled", Reason: "requested"}
		}
		return mcpCallStatus{State: "failed", Reason: "audio_not_ready"}
	}
	if ready.Interactive && cfg.interactive != nil {
		cfg.interactive()
	}
	ws.SetReadDeadline(time.Time{})
	local, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unixpacket", socket)
	if err != nil {
		return mcpCallStatus{State: "failed", Reason: "modem_unavailable"}
	}
	defer local.Close()
	loop, stop := context.WithCancel(ctx)
	defer stop()
	type packet struct {
		data   []byte
		finish *mediaEvent
	}
	incoming := make(chan packet, 4)
	radio := make(chan []byte, 4)
	go func() {
		defer close(incoming)
		for {
			kind, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var p packet
			switch {
			case kind == websocket.BinaryMessage && len(data) == pcmFrameBytes:
				p.data = data
			case kind == websocket.TextMessage:
				var event mediaEvent
				if json.Unmarshal(data, &event) != nil {
					return
				}
				switch event.Type {
				case "voice.transcript":
					if !ready.Interactive || strings.TrimSpace(event.Text) == "" || len(event.Text) > 1600 {
						return
					}
				case "call.finish":
					if (event.Outcome != "confirmed" && event.Outcome != "needs_user" && event.Outcome != "not_confirmed") || len(event.Summary) > 1600 || strings.TrimSpace(event.Summary) == "" {
						return
					}
				default:
					return
				}
				p.finish = &event
			default:
				return
			}
			select {
			case incoming <- p:
			case <-loop.Done():
				return
			}
		}
	}()
	go func() {
		defer close(radio)
		for {
			var frame [pcmFrameBytes + 1]byte
			n, err := local.Read(frame[:])
			if err != nil {
				return
			}
			select {
			case radio <- frame[:n]:
			case <-loop.Done():
				return
			}
		}
	}()
	if ctx.Err() != nil {
		return mcpCallStatus{State: "cancelled", Reason: "requested"}
	}
	local.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err = local.Write([]byte("DIAL " + args.Number)); err != nil {
		return mcpCallStatus{State: "failed", Reason: "modem_unavailable"}
	}
	connected := false
	end := func(reason string) mcpCallStatus {
		if ctx.Err() != nil {
			return mcpCallStatus{State: "cancelled", Reason: "requested"}
		}
		if connected {
			return mcpCallStatus{State: "ended", Reason: reason, Outcome: "unknown"}
		}
		return mcpCallStatus{State: "failed", Reason: reason}
	}
	limit := time.NewTimer(50 * time.Second)
	defer limit.Stop()
	var cadence *time.Ticker
	var tick <-chan time.Time
	var playback [][]byte
	var finish *mediaEvent
	for {
		if finish != nil && len(playback) == 0 {
			return mcpCallStatus{State: "ended", Reason: "task_finished", Outcome: finish.Outcome, Summary: finish.Summary}
		}
		// Pause only worker input while the phone drains its bounded audio queue.
		// Radio events, cancellation and the playback clock remain selectable.
		next := incoming
		if len(playback) >= 25 || finish != nil {
			next = nil
		}
		select {
		case <-ctx.Done():
			return end("requested")
		case <-limit.C:
			if connected {
				return end("time_limit")
			}
			return end("no_answer")
		case <-tick:
			var silence [pcmFrameBytes]byte
			data := silence[:]
			if len(playback) > 0 {
				data = playback[0]
				playback = playback[1:]
			}
			local.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			if _, err := local.Write(data); err != nil {
				return end("modem_disconnected")
			}
		case message := <-cfg.speech:
			if write(message) != nil {
				return end("audio_disconnected")
			}
		case p, ok := <-next:
			if !ok {
				return end("audio_disconnected")
			}
			if !connected {
				return end("premature_audio")
			}
			if p.finish != nil && p.finish.Type == "voice.transcript" {
				if cfg.heard != nil {
					cfg.heard(p.finish.Text)
				}
				continue
			}
			if p.finish != nil {
				finish = p.finish
				continue
			}
			playback = append(playback, p.data)
		case data, ok := <-radio:
			if !ok {
				return end("modem_disconnected")
			}
			if len(data) == pcmFrameBytes {
				if connected {
					ws.SetWriteDeadline(time.Now().Add(time.Second))
					if ws.WriteMessage(websocket.BinaryMessage, data) != nil {
						return end("audio_disconnected")
					}
				}
				continue
			}
			var state string
			switch string(data) {
			case "DIALING":
				state = "dialing"
			case "RINGING":
				state = "ringing"
			case "CONNECTED":
				if connected {
					continue
				}
				connected = true
				state = "connected"
				limit.Reset(time.Duration(cfg.MaxCallSeconds) * time.Second)
				cadence = time.NewTicker(20 * time.Millisecond)
				defer cadence.Stop()
				tick = cadence.C
			case "ENDED":
				local.Close()
				if finish != nil {
					return mcpCallStatus{State: "ended", Reason: "remote_hangup", Outcome: finish.Outcome, Summary: finish.Summary}
				}
				if !connected || !ready.FinalizeOnHangup {
					return end("remote_hangup")
				}
				cadence.Stop()
				progress("finalizing")
				if write(map[string]string{"type": "call.state", "state": "ended"}) != nil {
					return end("remote_hangup")
				}
				limit.Reset(12 * time.Second)
				for {
					select {
					case <-ctx.Done():
						return end("requested")
					case <-limit.C:
						return end("remote_hangup")
					case p, ok := <-incoming:
						if !ok {
							return end("remote_hangup")
						}
						if p.finish != nil && p.finish.Type == "call.finish" {
							return mcpCallStatus{State: "ended", Reason: "remote_hangup", Outcome: p.finish.Outcome, Summary: p.finish.Summary}
						}
					}
				}
			case "BUSY", "REJECTED":
				return end("modem_busy_or_not_ready")
			default:
				return end("modem_protocol_error")
			}
			progress(state)
			if write(map[string]string{"type": "call.state", "state": state}) != nil {
				return end("audio_disconnected")
			}
		}
	}
}
