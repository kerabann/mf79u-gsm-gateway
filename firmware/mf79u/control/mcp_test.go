package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpTestTransport struct{ token string }

func (a mcpTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCPDiscoveryRolesAndSettings(t *testing.T) {
	a := &App{dir: t.TempDir(), settings: defaults(), applied: defaults()}
	a.settings.SIP.Password = "stored-credential"
	a.mcp = &deviceMCP{app: a}
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	defer srv.Close()
	endpoint := srv.URL + "/mcp"
	probe := func(token, origin string, code int) {
		t.Helper()
		req, _ := http.NewRequest("POST", endpoint, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", origin)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("got HTTP %d, want %d", resp.StatusCode, code)
		}
	}
	probe("", "", 404)
	cfg := mcpConfig{AdminToken: strings.Repeat("a", 36), CallToken: strings.Repeat("b", 36), WorkerToken: strings.Repeat("c", 32)}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(a.dir, mcpConfigName), data, 0600); err != nil {
		t.Fatal(err)
	}
	probe("invalid", "", 401)
	probe(cfg.AdminToken, "https://example.invalid", 403)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		t.Run(version, func(t *testing.T) {
			connect := func(token string) *mcp.ClientSession {
				t.Helper()
				client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
				stream := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: mcpTestTransport{token}}, DisableStandaloneSSE: true}
				session, err := client.Connect(ctx, stream, &mcp.ClientSessionOptions{ProtocolVersion: version})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = session.Close() })
				return session
			}
			callSession := connect(cfg.CallToken)
			list, err := callSession.ListTools(ctx, nil)
			if err != nil || len(list.Tools) != 5 {
				t.Fatalf("call token tools: %v %v", list, err)
			}
			forbidden, err := callSession.CallTool(ctx, &mcp.CallToolParams{Name: "settings_get"})
			if err == nil && !forbidden.IsError {
				t.Fatal("call token used an admin tool")
			}
			admin := connect(cfg.AdminToken)
			list, err = admin.ListTools(ctx, nil)
			if err != nil || len(list.Tools) != 21 {
				t.Fatalf("administrator tools: %v %v", list, err)
			}
			out, err := admin.CallTool(ctx, &mcp.CallToolParams{
				Name: "settings_update", Arguments: map[string]any{"patch": map[string]any{"sip": map[string]any{"codecs": []string{"PCMA", "OPUS"}}}},
			})
			if err != nil || out.IsError {
				data, _ := json.Marshal(out)
				t.Fatalf("settings_update: %s %v", data, err)
			}
			text, _ := json.Marshal(out)
			saved, err := readSettings(a.dir)
			if err != nil || saved.SIP.Password != "stored-credential" || saved.SIP.Codecs[0] != "PCMA" || bytes.Contains(text, []byte("stored-credential")) {
				t.Fatal("partial patch changed or disclosed stored credentials")
			}
			out, err = admin.CallTool(ctx, &mcp.CallToolParams{
				Name: "settings_update", Arguments: map[string]any{"patch": map[string]any{"sip": map[string]any{"codecs": []string{"unsupported"}}}},
			})
			if err != nil || !out.IsError || a.settings.SIP.Codecs[0] != "PCMA" {
				t.Fatal("invalid codec changed the saved settings")
			}
		})
	}
}

func TestMCPCallRetryAndCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.json")
	started := make(chan struct{}, 1)
	manager := &mcpCalls{path: path, run: func(ctx context.Context, _ mcpConfig, _ mcpCallArgs, progress func(string)) mcpCallStatus {
		progress("ringing")
		started <- struct{}{}
		<-ctx.Done()
		return mcpCallStatus{State: "cancelled"}
	}}
	cfg := mcpConfig{CallToken: strings.Repeat("c", 32)}
	args := mcpCallArgs{RequestID: "synthetic-request-01", Number: "+12025550101", Task: "isolated fixture"}
	first, err := manager.start(cfg, args)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	second, err := manager.start(cfg, args)
	if err != nil || first.CallID != second.CallID {
		t.Fatalf("request replay: %v", err)
	}
	different := args
	different.Task = "changed"
	if _, err := manager.start(cfg, different); err == nil {
		t.Fatal("conflicting replay accepted")
	}
	if _, err := manager.hangup(first.CallID); err != nil {
		t.Fatal(err)
	}
	status, err := manager.status(context.Background(), mcpStatusArgs{first.CallID, 2})
	if err != nil || !status.Finished || status.State != "cancelled" {
		t.Fatalf("cancel: %v %v", status, err)
	}
	reopened := &mcpCalls{path: path}
	replay, err := reopened.start(cfg, args)
	if err != nil || replay.CallID != first.CallID || !replay.Finished || replay.State != "unknown" {
		t.Fatalf("retry after restart: %v %v", replay, err)
	}
	data, _ := os.ReadFile(path)
	if bytes.Contains(data, []byte(args.Number)) || bytes.Contains(data, []byte(args.Task)) {
		t.Fatal("call input stored in receipt")
	}
}

func TestMCPRejectsMalformedConfiguration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, mcpConfigName)
	data := fmt.Sprintf(`{"adminToken":%q}`, strings.Repeat("a", 36))
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadMCPConfig(dir); err == nil {
		t.Fatal("insecure config accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(file, data)
	file.Close()
	if _, err := loadMCPConfig(dir); err != nil {
		t.Fatal(err)
	}
}
