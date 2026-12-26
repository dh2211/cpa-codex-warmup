package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	resourceStatusPath = "/status"
	adminStatusPath    = "/codex-warmup/status"
	adminRunPath       = "/codex-warmup/run"
)

type managementRegistration struct {
	Routes    []pluginapi.ManagementRoute `json:"routes,omitempty"`
	Resources []pluginapi.ResourceRoute   `json:"resources,omitempty"`
}

func managementRegistrationResponse() managementRegistration {
	return managementRegistration{
		Routes: []pluginapi.ManagementRoute{
			{
				Method:      http.MethodGet,
				Path:        adminStatusPath,
				Description: "Returns Codex warmup scheduling status as JSON.",
			},
			{
				Method:      http.MethodPost,
				Path:        adminRunPath,
				Description: "Manually probes one eligible Codex auth with auth_id, or all eligible auths when omitted.",
			},
		},
		Resources: []pluginapi.ResourceRoute{
			{
				Path:        resourceStatusPath,
				Menu:        "Codex Warmup",
				Description: "Shows an aggregate and anonymized Codex warmup status summary.",
			},
		},
	}
}

type managementRequest struct {
	Method         string
	Path           string
	Headers        http.Header
	Query          url.Values
	Body           []byte
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type managementErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type managementErrorResponse struct {
	OK    bool                  `json:"ok"`
	Error managementErrorDetail `json:"error"`
}

func (rt *pluginRuntime) handleManagement(req managementRequest) pluginapi.ManagementResponse {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	path := normalizeHTTPPath(req.Path)
	switch {
	case method == http.MethodGet && isResourceDashboardPath(path):
		return rt.dashboardResponse()
	case strings.HasSuffix(path, adminStatusPath):
		if method != http.MethodGet {
			return managementError(http.StatusMethodNotAllowed, "method_not_allowed", "use GET for the Codex warmup status route")
		}
		status := rt.status()
		if !status.Initialized {
			return managementError(http.StatusServiceUnavailable, "not_initialized", "Codex warmup runtime is not initialized")
		}
		return managementJSON(http.StatusOK, status)
	case strings.HasSuffix(path, adminRunPath):
		if method != http.MethodPost {
			return managementError(http.StatusMethodNotAllowed, "method_not_allowed", "use POST for the Codex warmup run route")
		}
		return rt.handleManagementRun(req)
	default:
		return managementError(http.StatusNotFound, "not_found", "Codex warmup route not found")
	}
}

func (rt *pluginRuntime) handleManagementRun(req managementRequest) pluginapi.ManagementResponse {
	authID := ""
	if body := bytes.TrimSpace(req.Body); len(body) > 0 {
		if bytes.Equal(body, []byte("null")) {
			return managementError(http.StatusBadRequest, "invalid_json", "request body must be a JSON object with an optional non-empty string auth_id field")
		}
		var input struct {
			AuthID json.RawMessage `json:"auth_id"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			return managementError(http.StatusBadRequest, "invalid_json", "request body must be a JSON object with an optional non-empty string auth_id field")
		}
		if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return managementError(http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		}
		if input.AuthID != nil {
			rawAuthID := bytes.TrimSpace(input.AuthID)
			if bytes.Equal(rawAuthID, []byte("null")) {
				return managementError(http.StatusBadRequest, "invalid_json", "auth_id must be a non-empty string")
			}
			var value string
			if err := json.Unmarshal(rawAuthID, &value); err != nil {
				return managementError(http.StatusBadRequest, "invalid_json", "auth_id must be a non-empty string")
			}
			authID = strings.TrimSpace(value)
			if authID == "" {
				return managementError(http.StatusBadRequest, "invalid_json", "auth_id must be a non-empty string")
			}
		}
	}
	if authID == "" && req.Query != nil {
		authID = strings.TrimSpace(req.Query.Get("auth_id"))
	}
	result, err := rt.trigger(authID)
	if err != nil {
		switch {
		case errors.Is(err, errAuthNotFound):
			return managementError(http.StatusNotFound, "auth_not_found", err.Error())
		case errors.Is(err, errAuthNotEligible):
			return managementError(http.StatusConflict, "auth_not_eligible", err.Error())
		case errors.Is(err, errAuthInFlight):
			return managementError(http.StatusConflict, "auth_in_flight", err.Error())
		case errors.Is(err, errAuthLeased):
			return managementError(http.StatusConflict, "auth_leased", err.Error())
		case errors.Is(err, errServiceStopped):
			return managementError(http.StatusServiceUnavailable, "service_stopped", err.Error())
		default:
			return managementError(http.StatusInternalServerError, "trigger_failed", err.Error())
		}
	}
	if result.Accepted == nil {
		result.Accepted = make([]string, 0)
	}
	return managementJSON(http.StatusAccepted, struct {
		OK         bool          `json:"ok"`
		Accepted   []string      `json:"accepted_auth_ids"`
		Skipped    []triggerSkip `json:"skipped,omitempty"`
		Message    string        `json:"message"`
		AuthFilter string        `json:"auth_id,omitempty"`
	}{
		OK:         true,
		Accepted:   result.Accepted,
		Skipped:    result.Skipped,
		Message:    "manual probe scheduled for eligible Codex auths; parked state and next run time were reset; active leases are respected",
		AuthFilter: authID,
	})
}

func (rt *pluginRuntime) dashboardResponse() pluginapi.ManagementResponse {
	status := rt.status()
	body := renderDashboard(status)
	return pluginapi.ManagementResponse{
		StatusCode: http.StatusOK,
		Headers: http.Header{
			"Content-Type":  []string{"text/html; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: body,
	}
}

func managementJSON(statusCode int, value any) pluginapi.ManagementResponse {
	raw, err := json.Marshal(value)
	if err != nil {
		return managementError(http.StatusInternalServerError, "encode_failed", err.Error())
	}
	return pluginapi.ManagementResponse{
		StatusCode: statusCode,
		Headers: http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: raw,
	}
}

func managementError(statusCode int, code, message string) pluginapi.ManagementResponse {
	raw, _ := json.Marshal(managementErrorResponse{
		OK: false,
		Error: managementErrorDetail{
			Code:    code,
			Message: message,
		},
	})
	return pluginapi.ManagementResponse{
		StatusCode: statusCode,
		Headers: http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: raw,
	}
}

func normalizeHTTPPath(raw string) string {
	path := strings.TrimSpace(raw)
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		path = path[:idx]
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return "/"
	}
	return path
}

func isResourceDashboardPath(path string) bool {
	if path == "/status" {
		return true
	}
	if strings.Contains(path, "/resource/") && strings.HasSuffix(path, "/status") {
		return true
	}
	if strings.HasPrefix(path, "/plugins/codex-warmup/") && strings.HasSuffix(path, "/status") {
		return true
	}
	return false
}

func renderDashboard(status statusResponse) []byte {
	var out bytes.Buffer
	out.WriteString("<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">")
	out.WriteString("<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">")
	out.WriteString("<meta http-equiv=\"refresh\" content=\"30\">")
	out.WriteString("<title>Codex Warmup</title><style>")
	out.WriteString("body{font-family:-apple-system,BlinkMacSystemFont,\"Segoe UI\",sans-serif;margin:2rem;color:#1f2933;line-height:1.45;background:#fafbfc}main{max-width:1400px;margin:0 auto}h1{margin:0 0 .25rem}h2{margin:2rem 0 .75rem;font-size:1.1rem}.muted{color:#616e7c}.cards{display:grid;grid-template-columns:repeat(auto-fit,minmax(170px,1fr));gap:.75rem}.card{background:#fff;border:1px solid #d9e2ec;border-radius:8px;padding:.75rem 1rem}.card .value{font-size:1.5rem;font-weight:650}.card .label{font-size:.8rem;color:#616e7c;text-transform:uppercase;letter-spacing:.04em}dl{display:grid;grid-template-columns:max-content 1fr;gap:.3rem .9rem;background:#fff;border:1px solid #d9e2ec;border-radius:8px;padding:1rem}dt{font-weight:600}dd{margin:0}code,pre{background:#f0f4f8;border-radius:5px}code{padding:.1rem .3rem;word-break:break-word}pre{padding:.75rem;overflow:auto;white-space:pre-wrap}table{width:100%;border-collapse:collapse;background:#fff;border:1px solid #d9e2ec;font-size:.88rem}th,td{padding:.55rem .65rem;border-bottom:1px solid #e4ebf2;text-align:left;vertical-align:top}th{background:#f0f4f8;position:sticky;top:0;white-space:nowrap}.table-wrap{overflow-x:auto;border-radius:8px}.badge{display:inline-block;padding:.05rem .4rem;border-radius:999px;font-size:.75rem;font-weight:600;margin:0 .15rem .15rem 0;background:#e4ebf2}.badge.ok{background:#e3f9e5;color:#1b6535}.badge.warn{background:#fff3c4;color:#8d2b0b}.badge.err{background:#ffe3e3;color:#a61b1b}.warning{background:#fff8e1;border:1px solid #f0b429;border-radius:8px;padding:.75rem 1rem;margin:1rem 0}.error{background:#ffe3e3;border:1px solid #e12d39;border-radius:8px;padding:.75rem 1rem;margin:1rem 0}</style></head><body><main>")
	out.WriteString("<h1>Codex Warmup</h1>")
	out.WriteString("<p class=\"muted\">Plugin <code>")
	out.WriteString(html.EscapeString(status.Plugin))
	out.WriteString("</code> version <code>")
	out.WriteString(html.EscapeString(status.Version))
	out.WriteString("</code> &middot; generated ")
	out.WriteString(html.EscapeString(status.GeneratedAt.Format(time.RFC3339)))
	out.WriteString(" &middot; refreshes every 30s</p>")

	if status.Service.LastReconcileError != "" {
		out.WriteString("<div class=\"error\"><strong>Auth list reconciliation failed.</strong> See the authenticated management status for details.</div>")
	}
	if status.Quiesced {
		out.WriteString("<div class=\"warning\"><strong>Quiesced:</strong> scheduling is paused until the plugin is reconfigured or reloaded.</div>")
	}
	if status.Closed {
		out.WriteString("<div class=\"error\"><strong>Shut down:</strong> this plugin runtime is stopping.</div>")
	}

	out.WriteString("<h2>Summary</h2><div class=\"cards\">")
	writeCard(&out, "Total tracked", fmt.Sprintf("%d", status.Summary.Total))
	writeCard(&out, "Eligible Codex", fmt.Sprintf("%d", status.Summary.Eligible))
	writeCard(&out, "Due now", fmt.Sprintf("%d", status.Summary.Due))
	writeCard(&out, "In flight", fmt.Sprintf("%d", status.Summary.InFlight))
	writeCard(&out, "Parked", fmt.Sprintf("%d", status.Summary.Parked))
	writeCard(&out, "Leased", fmt.Sprintf("%d", status.Summary.Leased))
	out.WriteString("</div>")

	out.WriteString("<h2>Service</h2><dl>")
	writeDefinition(&out, "initialized", fmt.Sprintf("%t", status.Initialized))
	writeDefinition(&out, "quiesced", fmt.Sprintf("%t", status.Quiesced))
	writeDefinition(&out, "closed", fmt.Sprintf("%t", status.Closed))
	writeDefinition(&out, "last_reconcile_at", formatTime(status.Service.LastReconcileAt))
	out.WriteString("</dl>")

	out.WriteString("<h2>Codex auths</h2>")
	if len(status.Auths) == 0 {
		out.WriteString("<p class=\"muted\">No Codex auths have been reconciled yet.</p>")
		out.WriteString("</main></body></html>")
		return out.Bytes()
	}
	out.WriteString("<div class=\"table-wrap\"><table><thead><tr>")
	for _, heading := range []string{"Auth", "State", "Scheduling"} {
		out.WriteString("<th>")
		out.WriteString(html.EscapeString(heading))
		out.WriteString("</th>")
	}
	out.WriteString("</tr></thead><tbody>")
	for i, item := range status.Auths {
		out.WriteString(fmt.Sprintf("<tr><td>Auth %d</td><td>", i+1))
		if item.Eligible {
			out.WriteString("<span class=\"badge ok\">eligible</span>")
		} else {
			out.WriteString("<span class=\"badge\">not eligible</span>")
		}
		if item.Disabled {
			out.WriteString("<span class=\"badge err\">disabled</span>")
		}
		if item.Unavailable {
			out.WriteString("<span class=\"badge warn\">unavailable</span>")
		}
		if !item.Present {
			out.WriteString("<span class=\"badge warn\">not present</span>")
		}
		out.WriteString("</td><td>")
		wrote := false
		if item.InFlight {
			out.WriteString("<span class=\"badge ok\">in flight</span>")
			wrote = true
		}
		if item.LeaseActive {
			out.WriteString("<span class=\"badge warn\">leased</span>")
			wrote = true
		}
		if item.Parked {
			out.WriteString("<span class=\"badge err\">parked</span>")
			wrote = true
		}
		if item.Due && !item.InFlight && !item.LeaseActive {
			out.WriteString("<span class=\"badge warn\">due</span>")
			wrote = true
		}
		if !wrote {
			out.WriteString("<span class=\"muted\">idle</span>")
		}
		out.WriteString("</td></tr>")
	}
	out.WriteString("</tbody></table></div>")
	out.WriteString("</main></body></html>")
	return out.Bytes()
}

func writeCard(out *bytes.Buffer, label, value string) {
	out.WriteString("<div class=\"card\"><div class=\"value\">")
	out.WriteString(html.EscapeString(value))
	out.WriteString("</div><div class=\"label\">")
	out.WriteString(html.EscapeString(label))
	out.WriteString("</div></div>")
}

func writeDefinition(out *bytes.Buffer, key, value string) {
	out.WriteString("<dt>")
	out.WriteString(html.EscapeString(key))
	out.WriteString("</dt><dd><code>")
	out.WriteString(html.EscapeString(value))
	out.WriteString("</code></dd>")
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
