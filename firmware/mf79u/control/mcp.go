package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gorilla/websocket"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpConfigName = "mcp-voice.json"

type mcpConfig struct {
	CallToken      string                 `json:"callToken,omitempty"`
	AdminToken     string                 `json:"adminToken,omitempty"`
	WorkerToken    string                 `json:"workerToken,omitempty"`
	MaxCallSeconds int                    `json:"maxCallSeconds,omitempty"`
	media          <-chan *websocket.Conn `json:"-"`
	speech         <-chan mediaEvent
	interactive    func()
	heard          func(string)
}

func loadMCPConfig(dir string) (mcpConfig, error) {
	var cfg mcpConfig
	path := filepath.Join(dir, mcpConfigName)
	info, err := os.Lstat(path)
	if err != nil {
		return cfg, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return cfg, errors.New("invalid MCP configuration file")
	}
	file, err := os.Open(path)
	if err != nil {
		return cfg, err
	}
	defer file.Close()
	dec := json.NewDecoder(io.LimitReader(file, 4097))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return mcpConfig{}, errors.New("invalid MCP configuration JSON")
	}
	validToken := func(s string, min int) bool {
		return len(s) >= min && len(s) <= 512 && strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) < 0
	}
	if (cfg.CallToken == "" && cfg.AdminToken == "") ||
		(cfg.CallToken != "" && !validToken(cfg.CallToken, 32)) ||
		(cfg.AdminToken != "" && !validToken(cfg.AdminToken, 32)) ||
		(cfg.CallToken != "" && cfg.CallToken == cfg.AdminToken) ||
		(cfg.WorkerToken != "" && (!validToken(cfg.WorkerToken, 32) || cfg.WorkerToken == cfg.CallToken || cfg.WorkerToken == cfg.AdminToken)) {
		return mcpConfig{}, errors.New("invalid MCP credentials")
	}
	if cfg.MaxCallSeconds == 0 {
		cfg.MaxCallSeconds = 480
	}
	if cfg.MaxCallSeconds < 30 || cfg.MaxCallSeconds > 1800 {
		return mcpConfig{}, errors.New("MCP call limit must be 30 to 1800 seconds")
	}
	return cfg, nil
}

type mcpAccessKey struct{}

type deviceMCP struct {
	app                   *App
	once                  sync.Once
	calls                 *mcpCalls
	callOnly, admin, full http.Handler
}

func (d *deviceMCP) setup() {
	d.calls = &mcpCalls{path: filepath.Join(d.app.dir, "mcp-call-receipts.json"), run: runMCPCall}
	for _, profile := range []struct {
		handler      *http.Handler
		calls, admin bool
	}{
		{&d.callOnly, true, false},
		{&d.admin, false, true},
		{&d.full, true, true},
	} {
		server := mcp.NewServer(&mcp.Implementation{Name: "mf79u", Title: "ZTE MF79U", Version: controlVersion}, nil)
		if profile.calls {
			d.calls.addTools(server)
		}
		if profile.admin {
			d.app.addMCPAdminTools(server)
		}
		*profile.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
			&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	}
}

func (d *deviceMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadMCPConfig(d.app.dir)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	supplied := sha256.Sum256([]byte(token))
	callToken, adminToken := sha256.Sum256([]byte(cfg.CallToken)), sha256.Sum256([]byte(cfg.AdminToken))
	canCall := cfg.CallToken != "" && subtle.ConstantTimeCompare(supplied[:], callToken[:]) == 1
	canAdmin := cfg.AdminToken != "" && subtle.ConstantTimeCompare(supplied[:], adminToken[:]) == 1
	workerToken := sha256.Sum256([]byte(cfg.WorkerToken))
	worker := cfg.WorkerToken != "" && subtle.ConstantTimeCompare(supplied[:], workerToken[:]) == 1
	if !found || !strings.EqualFold(scheme, "Bearer") || (!canCall && !canAdmin && !worker) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="MF79U MCP"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	d.once.Do(d.setup)
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/mcp/audio/") && cfg.CallToken != "" {
		d.calls.serveMedia(w, r, worker)
		return
	}
	if worker || r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	handler := d.callOnly
	if canAdmin && cfg.CallToken != "" {
		handler = d.full
	} else if canAdmin {
		handler = d.admin
	}
	r.Body = http.MaxBytesReader(w, r.Body, 65536)
	handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpAccessKey{}, cfg)))
}
