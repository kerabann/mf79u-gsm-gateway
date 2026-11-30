package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type deviceSettingsPatch struct {
	Patch map[string]any `json:"patch" jsonschema:"Object containing only the settings to change. Supported top-level keys are voiceMode, vowifi, sip, wifi, internetSharing, and lan. Read settings_get for field names. Nested objects are partial; arrays replace the existing array. Use an explicit empty password to clear it."`
}

func (a *App) patchMCPSettings(args deviceSettingsPatch) (Settings, error) {
	if len(args.Patch) == 0 {
		return Settings{}, errors.New("Provide at least one setting")
	}
	for key, value := range args.Patch {
		switch key {
		case "voiceMode", "vowifi", "sip", "wifi", "internetSharing", "lan":
		default:
			return Settings{}, errors.New("Unknown or read-only setting")
		}
		if value == nil {
			return Settings{}, errors.New("Use a concrete setting value")
		}
	}
	raw, _ := json.Marshal(args.Patch)
	a.configureMu.Lock()
	defer a.configureMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	// Deep copy keeps a failed patch from mutating slices in the saved profile.
	base, _ := json.Marshal(a.settings)
	var edited Settings
	if err := json.Unmarshal(base, &edited); err != nil {
		return Settings{}, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&edited); err != nil {
		return Settings{}, errors.New("Unknown setting or invalid value type")
	}
	_, err := a.saveSettingsLocked(edited)
	return publicSettings(a.settings), err
}

type mcpAdminResponse struct {
	header http.Header
	status int
	buffer bytes.Buffer
}

func (r *mcpAdminResponse) Header() http.Header { return r.header }
func (r *mcpAdminResponse) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}
func (r *mcpAdminResponse) Write(data []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.buffer.Write(data)
}

func addAdminTool[Args any](a *App, s *mcp.Server, name, description, method, path string, vendorAuth bool, query func(Args) url.Values) {
	tool := &mcp.Tool{Name: name, Description: description}
	if method == http.MethodGet {
		tool.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args Args) (*mcp.CallToolResult, map[string]any, error) {
		input, _ := json.Marshal(args)
		target, err := url.Parse(path)
		if err != nil {
			return nil, nil, err
		}
		if query != nil {
			target.RawQuery = query(args).Encode()
		}
		request := &http.Request{Method: method, URL: target, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(input))}
		request.Header.Set("Content-Type", "application/json")
		session := &Session{}
		if vendorAuth {
			v, key, err := a.localSMSVendor()
			if err != nil {
				return nil, nil, errors.New("Local modem authentication is unavailable")
			}
			session = &Session{v: v, vendorKey: key}
		}
		response := &mcpAdminResponse{header: make(http.Header)}
		a.serveAuthenticated(response, request.WithContext(ctx), session)
		var output map[string]any
		_ = json.Unmarshal(response.buffer.Bytes(), &output)
		if response.status < 200 || response.status >= 300 {
			if message, ok := output["error"].(string); ok {
				return nil, nil, errors.New(message)
			}
			return nil, nil, errors.New("Modem rejected the operation")
		}
		return nil, output, nil
	})
}

type mcpNoArgs struct{}
type mcpNetworkArgs struct {
	Token string `json:"token" jsonschema:"Token returned by settings_apply or in the pendingNetwork field of device_status."`
}
type mcpConfirmArgs struct {
	Confirm bool `json:"confirm" jsonschema:"True only when the owner explicitly requested this action."`
}
type mcpIMEIArgs struct {
	IMEI    string `json:"imei" jsonschema:"Verified 15-digit IMEI for this device."`
	Confirm bool   `json:"confirm" jsonschema:"True only when the device owner explicitly confirmed this IMEI write."`
}
type mcpPasswordArgs struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
	ConfirmPassword string `json:"confirmPassword"`
}
type mcpSSHArgs struct {
	Enabled         bool   `json:"enabled"`
	Password        string `json:"password,omitempty" jsonschema:"Optional new SSH password. Omit to retain the current password."`
	ConfirmPassword string `json:"confirmPassword,omitempty"`
}
type mcpTelegramArgs struct {
	Enabled         bool   `json:"enabled"`
	BotToken        string `json:"botToken,omitempty" jsonschema:"Optional new bot token. Omit to retain the previously configured token when botTokenSet is true."`
	BotTokenSet     bool   `json:"botTokenSet,omitempty"`
	ChatID          string `json:"chatId"`
	Interface       string `json:"interface" jsonschema:"Uplink interface such as bridge0 (USB) or wlan0-vxd (Wi-Fi Client)."`
	DeleteAfterSend bool   `json:"deleteAfterSend"`
}
type mcpLogsArgs struct {
	Source string `json:"source" jsonschema:"Log source: native, ssh, or kernel."`
}
type mcpInboxArgs struct {
	Storage string `json:"storage,omitempty" jsonschema:"modem or sim. Default: modem."`
}
type mcpSMSArgs struct {
	Action string   `json:"action" jsonschema:"send, read, or delete. Send and delete require the owner's authorization."`
	IDs    []string `json:"ids,omitempty" jsonschema:"Message IDs to mark read or delete."`
	Number string   `json:"number,omitempty" jsonschema:"Destination number for send."`
	Text   string   `json:"text,omitempty" jsonschema:"Message body for send."`
}

func (a *App) addMCPAdminTools(s *mcp.Server) {
	get, post, put := http.MethodGet, http.MethodPost, http.MethodPut
	addAdminTool[mcpNoArgs](a, s, "device_status", "Get radio, SIP/IMS, Wi-Fi, USB, Telegram and pending network status.", get, "/api/status", true, nil)
	addAdminTool[mcpNoArgs](a, s, "settings_get", "Read saved modem settings for cellular and VoWiFi, SIP accounts and codecs, Wi-Fi, USB/LAN, DHCP and Telegram. Stored credentials are redacted.", get, "/api/settings", false, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "settings_update", Description: "Save a partial modem settings update. Existing fields and credentials remain unless explicitly supplied. Use settings_apply for runtime changes. For Telegram use telegram_update."},
		func(_ context.Context, _ *mcp.CallToolRequest, args deviceSettingsPatch) (*mcp.CallToolResult, Settings, error) {
			out, err := a.patchMCPSettings(args)
			return nil, out, err
		})
	addAdminTool[mcpNoArgs](a, s, "settings_apply", "Apply saved settings. Changed Wi-Fi or LAN settings use a 90-second rollback window. Reconnect to the intended address and verify device_status before confirming the change.", post, "/api/apply", false, nil)
	addAdminTool[mcpNetworkArgs](a, s, "network_confirm", "Confirm a reachable pending Wi-Fi or LAN configuration after validating it.", post, "/api/network/confirm", false, nil)
	addAdminTool[mcpNetworkArgs](a, s, "network_rollback", "Revert a pending Wi-Fi or LAN configuration.", post, "/api/network/rollback", false, nil)
	addAdminTool[mcpNoArgs](a, s, "wifi_scan", "Scan for Wi-Fi access points when the modem is idle.", post, "/api/wifi/scan", false, nil)
	addAdminTool[mcpTelegramArgs](a, s, "telegram_update", "Save Telegram incoming SMS forwarding settings. Read current values using settings_get and carry botTokenSet forward to preserve the credential.", put, "/api/webhooks/telegram", false, nil)
	addAdminTool[mcpNoArgs](a, s, "system_info", "Get firmware, hardware, uptime, storage, SSH status and device IMEI.", get, "/api/system/info", true, nil)
	addAdminTool[mcpLogsArgs](a, s, "system_logs", "Get the bounded, redacted native, SSH or kernel log.", get, "/api/system/logs", false, func(a mcpLogsArgs) url.Values { return url.Values{"source": {a.Source}} })
	addAdminTool[mcpSSHArgs](a, s, "ssh_update", "Enable or disable the modem SSH service and optionally change its password.", put, "/api/system/ssh", false, nil)
	addAdminTool[mcpPasswordArgs](a, s, "admin_password_update", "Change the WebUI administrator password as specifically requested by the owner.", post, "/api/system/password", true, nil)
	addAdminTool[mcpIMEIArgs](a, s, "imei_update", "Apply the firmware's checked IMEI write and recovery procedure when explicitly authorized.", post, "/api/system/imei", false, nil)
	addAdminTool[mcpConfirmArgs](a, s, "device_reboot", "Reboot the modem after the owner explicitly requests a reboot.", post, "/api/system/reboot", false, nil)
	addAdminTool[mcpInboxArgs](a, s, "sms_list", "Read the requested modem or SIM inbox.", get, "/api/v1/sms/messages", true, func(a mcpInboxArgs) url.Values { return url.Values{"storage": {a.Storage}} })
	addAdminTool[mcpSMSArgs](a, s, "sms_action", "Send an authorized SMS, mark messages read, or delete identified messages. Sending uses the configured cellular or IMS path.", post, "/api/sms/action", true, nil)
}
