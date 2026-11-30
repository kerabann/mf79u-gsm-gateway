package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"

	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestMCPVoiceBridgeDuplex(t *testing.T) {
	t.Run("paced finish", func(t *testing.T) { checkVoiceDuplex(t, true, false) })
	t.Run("burst finish", func(t *testing.T) { checkVoiceDuplex(t, false, false) })
	t.Run("recipient hangup", func(t *testing.T) { checkVoiceDuplex(t, false, true) })
}
func checkVoiceDuplex(t *testing.T, paced, remoteEnds bool) {
	if runtime.GOOS != "linux" {
		t.Skip("B03 uses Linux Unix sequenced packets")
	}
	voice := ""
	if remoteEnds {
		voice = "meridian"
	}
	socket := filepath.Join(t.TempDir(), "voice.sock")
	listener, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: socket, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	listener.SetDeadline(time.Now().Add(6 * time.Second))
	fromSIM, fromAI := bytes.Repeat([]byte{0x12, 0x34}, 320), bytes.Repeat([]byte{0x56, 0x78}, 320)
	modemDone, cloudDone := make(chan error, 1), make(chan error, 1)
	const frames = 80
	silence := make([]byte, pcmFrameBytes)
	go func() {
		modemDone <- func() error {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(6 * time.Second))
			var packet [641]byte
			n, err := conn.Read(packet[:])
			if err != nil || string(packet[:n]) != "DIAL +12025550101" {
				return errors.New("missing initial dial request")
			}
			for _, state := range []string{"DIALING", "RINGING", "CONNECTED"} {
				if _, err = conn.Write([]byte(state)); err != nil {
					return err
				}
			}
			if _, err = conn.Write(fromSIM); err != nil {
				return err
			}
			for sequence := 1; sequence <= frames; {
				n, err = conn.Read(packet[:])
				if err != nil {
					return fmt.Errorf("audio stopped before frame %d: %w", sequence, err)
				}
				if bytes.Equal(packet[:n], silence) {
					continue
				}
				if n != len(fromAI) || packet[0] != byte(sequence) || !bytes.Equal(packet[1:n], fromAI[1:]) {
					return fmt.Errorf("incorrect audio at frame %d", sequence)
				}
				if remoteEnds {
					break
				}
				sequence++
			}
			if remoteEnds {
				if _, err := conn.Write([]byte("ENDED")); err != nil {
					return err
				}
			}
			for {
				if _, err = conn.Read(packet[:]); err != nil {
					return nil
				}
			}
		}()
	}()

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloudDone <- func() error {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return err
			}
			defer ws.Close()
			ws.SetReadDeadline(time.Now().Add(7 * time.Second))
			var event struct {
				Type       string
				SampleRate int
				Task       string
				Voice      string
			}
			if ws.ReadJSON(&event) != nil || event.Type != "voice.start" || event.SampleRate != 16000 || event.Task != "isolated fixture" || event.Voice != voice {
				return errors.New("missing contract")
			}
			if err := ws.WriteJSON(mediaEvent{Type: "voice.ready", FinalizeOnHangup: remoteEnds, Voice: event.Voice}); err != nil {
				return err
			}
			for _, state := range []string{"dialing", "ringing", "connected"} {
				var e struct{ Type, State string }
				if ws.ReadJSON(&e) != nil || e.Type != "call.state" || e.State != state {
					return errors.New("missing progress")
				}
			}
			kind, data, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, fromSIM) {
				return errors.New("missing SIM PCM")
			}
			for sequence := 1; sequence <= frames; sequence++ {
				frame := bytes.Clone(fromAI)
				frame[0] = byte(sequence)
				if err := ws.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					return err
				}
				if paced {
					time.Sleep(20 * time.Millisecond)
				}
			}
			if remoteEnds {
				var e struct{ Type, State string }
				if ws.ReadJSON(&e) != nil || e.State != "ended" {
					return errors.New("missing hangup notification")
				}
			}
			return ws.WriteJSON(mediaEvent{Type: "call.finish", Outcome: "confirmed", Summary: "Synthetic booking confirmed."})
		}()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var progress []string
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	media := make(chan *websocket.Conn, 1)
	media <- ws
	got := bridgeMCPCall(ctx, mcpConfig{media: media, MaxCallSeconds: 60}, mcpCallArgs{Number: "+12025550101", Task: "isolated fixture", Voice: voice}, func(state string) { progress = append(progress, state) }, socket)
	want := "[dialing ringing connected]"
	if remoteEnds {
		want = "[dialing ringing connected finalizing]"
	}
	if got.State != "ended" || got.Outcome != "confirmed" || fmt.Sprint(progress) != want {
		t.Errorf("unexpected call result %+v and progress %v", got, progress)
	}
	for _, done := range []chan error{modemDone, cloudDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Fatal("fixture did not finalize")
		}
	}
}

func TestMCPAttachedWorkerAndTextClient(t *testing.T) {
	cfg := mcpConfig{AdminToken: strings.Repeat("a", 40), CallToken: strings.Repeat("b", 40), WorkerToken: strings.Repeat("w", 40), MaxCallSeconds: 60}
	app := &App{dir: t.TempDir(), settings: defaults(), applied: defaults()}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(app.dir, mcpConfigName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	app.mcp = &deviceMCP{app: app}
	app.mcp.once.Do(app.mcp.setup)
	calls := app.mcp.calls
	calls.run = func(ctx context.Context, cfg mcpConfig, _ mcpCallArgs, progress func(string)) mcpCallStatus {
		select {
		case ws := <-cfg.media:
			defer ws.Close()
			cfg.interactive()
			progress("connected")
			cfg.heard("Recognized test turn")
			select {
			case phrase := <-cfg.speech:
				if phrase.Text != "Fixture reply" {
					return mcpCallStatus{State: "failed"}
				}
				cfg.heard("Second test turn")
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
		<-ctx.Done()
		return mcpCallStatus{State: "cancelled"}
	}
	srv := httptest.NewServer(http.HandlerFunc(app.serve))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call, err := calls.start(cfg, mcpCallArgs{RequestID: "speech-fixture-only", Number: "+12025550101", Task: "Test"})
	if err != nil {
		t.Fatal(err)
	}
	defer calls.hangup(call.CallID)
	get := func(path, token string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultClient.Do(req)
	}
	for _, p := range []struct {
		path, token string
		code        int
	}{
		{"/mcp/audio/next", cfg.CallToken, 403}, {"/mcp", cfg.WorkerToken, 404}, {"/mcp/audio/" + call.CallID, cfg.AdminToken, 404}, {"/mcp/audio/next", "wrong", 401},
	} {
		resp, err := get(p.path, p.token)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != p.code {
			t.Fatalf("role check: %d", resp.StatusCode)
		}
	}
	resp, err := get("/mcp/audio/next", cfg.WorkerToken)
	if err != nil {
		t.Fatal(err)
	}
	var job struct{ AudioPath string }
	err = json.NewDecoder(resp.Body).Decode(&job)
	resp.Body.Close()
	if err != nil || job.AudioPath != "/mcp/audio/"+call.CallID {
		t.Fatal("missing worker job")
	}
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+job.AudioPath, http.Header{"Authorization": {"Bearer " + cfg.WorkerToken}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	heard, err := calls.listen(ctx, listenArgs{CallID: call.CallID, WaitSeconds: 2})
	if err != nil || !heard.Status.Interactive || len(heard.Turns) != 1 {
		t.Fatalf("listen: %+v %v", heard, err)
	}
	reply := sayArgs{CallID: call.CallID, Sequence: 1, Text: "Fixture reply"}
	for i := 0; i < 2; i++ {
		if _, err = calls.say(reply); err != nil {
			t.Fatal(err)
		}
	}
	reply.Text = "conflict"
	if _, err = calls.say(reply); err == nil {
		t.Fatal("conflicting replay")
	}
	heard, err = calls.listen(ctx, listenArgs{CallID: call.CallID, After: 1, WaitSeconds: 2})
	if err != nil || len(heard.Turns) != 1 || heard.Turns[0].Sequence != 2 {
		t.Fatal("transcript cursor")
	}
}
