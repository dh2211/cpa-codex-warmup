package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
				Description: "Shows per-auth Codex 5-hour warmup schedules, history, and parked warnings.",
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
		var input struct {
			AuthID string `json:"auth_id"`
		}
		if err := json.Unmarshal(body, &input); err != nil {
			return managementError(http.StatusBadRequest, "invalid_json", "request body must be JSON with an optional auth_id field")
		}
		authID = strings.TrimSpace(input.AuthID)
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
			"Content-Type": []string{"text/html; charset=utf-8"},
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
			"Content-Type": []string{"application/json; charset=utf-8"},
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
			"Content-Type": []string{"application/json; charset=utf-8"},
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
		out.WriteString("<div class=\"error\"><strong>Auth list reconciliation failed:</strong> ")
		out.WriteString(html.EscapeString(status.Service.LastReconcileError))
		out.WriteString("</div>")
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

	out.WriteString("<h2>Configuration &amp; service</h2><dl>")
	if status.Config != nil {
		writeDefinition(&out, "model", status.Config.Model)
		writeDefinition(&out, "prompt", status.Config.Prompt)
		writeDefinition(&out, "max_output_tokens", fmt.Sprintf("%d", status.Config.MaxOutputTokens))
		writeDefinition(&out, "fire_delay_seconds", fmt.Sprintf("%d", status.Config.FireDelaySeconds))
		writeDefinition(&out, "reconcile_seconds", fmt.Sprintf("%d", status.Config.ReconcileSeconds))
		writeDefinition(&out, "retry_base_seconds", fmt.Sprintf("%d", status.Config.RetryBaseSeconds))
		writeDefinition(&out, "retry_max_seconds", fmt.Sprintf("%d", status.Config.RetryMaxSeconds))
		writeDefinition(&out, "lease_seconds", fmt.Sprintf("%d", status.Config.LeaseSeconds))
		writeDefinition(&out, "startup_delay_milliseconds", fmt.Sprintf("%d", status.Config.StartupDelayMillisecond))
	}
	writeDefinition(&out, "initialized", fmt.Sprintf("%t", status.Initialized))
	writeDefinition(&out, "quiesced", fmt.Sprintf("%t", status.Quiesced))
	writeDefinition(&out, "last_reconcile_at", formatTime(status.Service.LastReconcileAt))
	if status.Service.LastReconcileError != "" {
		writeDefinition(&out, "last_reconcile_error", status.Service.LastReconcileError)
	}
	out.WriteString("</dl>")

	out.WriteString("<h2>Codex auths</h2>")
	if len(status.Auths) == 0 {
		out.WriteString("<p class=\"muted\">No Codex auths have been reconciled yet.</p>")
		out.WriteString("</main></body></html>")
		return out.Bytes()
	}
	out.WriteString("<div class=\"table-wrap\"><table><thead><tr>")
	for _, heading := range []string{"Auth", "Status", "State", "Next run (UTC)", "Last attempt", "Last success", "Quota window", "Last error / warning"} {
		out.WriteString("<th>")
		out.WriteString(html.EscapeString(heading))
		out.WriteString("</th>")
	}
	out.WriteString("</tr></thead><tbody>")
	for _, item := range status.Auths {
		out.WriteString("<tr><td>")
		writeAuthIdentity(&out, &item.authState)
		out.WriteString("</td><td>")
		out.WriteString(html.EscapeString(item.Provider))
		out.WriteString("<br><span class=\"muted\">status=<code>")
		out.WriteString(html.EscapeString(item.Status))
		out.WriteString("</code></span><br>")
		if item.Disabled {
			out.WriteString("<span class=\"badge err\">disabled</span>")
		}
		if item.Unavailable {
			out.WriteString("<span class=\"badge warn\">unavailable</span>")
		}
		if !item.Present {
			out.WriteString("<span class=\"badge warn\">not present</span>")
		}
		if item.InFlight {
			out.WriteString("<span class=\"badge ok\">in flight</span>")
		}
		if item.LeaseActive {
			out.WriteString("<span class=\"badge warn\">leased</span>")
		}
		out.WriteString("</td><td>")
		if item.Eligible {
			out.WriteString("<span class=\"badge ok\">eligible</span>")
		} else {
			out.WriteString("<span class=\"badge\">not eligible</span>")
		}
		if item.Due && !item.InFlight {
			out.WriteString("<span class=\"badge warn\">due</span>")
		}
		if item.Parked {
			out.WriteString("<span class=\"badge err\">parked</span>")
			if item.ParkCode != "" {
				out.WriteString("<br><code>")
				out.WriteString(html.EscapeString(item.ParkCode))
				out.WriteString("</code>")
			}
		}
		out.WriteString("</td><td>")
		out.WriteString(html.EscapeString(formatTime(item.NextRunAt)))
		if !item.NextRunAt.IsZero() && item.NextRunAt.After(status.GeneratedAt) && !item.Parked {
			out.WriteString("<br><span class=\"muted\">in ")
			out.WriteString(html.EscapeString(item.NextRunAt.Sub(status.GeneratedAt).Round(time.Second).String()))
			out.WriteString("</span>")
		}
		out.WriteString("</td><td>")
		writeAttemptCell(&out, &item.authState)
		out.WriteString("</td><td>")
		out.WriteString(html.EscapeString(formatTime(item.LastSuccessAt)))
		out.WriteString("</td><td>")
		writeQuotaCell(&out, &item.authState)
		out.WriteString("</td><td>")
		writeMessagesCell(&out, &item.authState)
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

func writeAuthIdentity(out *bytes.Buffer, item *authState) {
	primary := strings.TrimSpace(item.Label)
	if primary == "" {
		primary = strings.TrimSpace(item.Email)
	}
	if primary == "" {
		primary = strings.TrimSpace(item.Name)
	}
	if primary == "" {
		primary = item.AuthID
	}
	out.WriteString("<strong>")
	out.WriteString(html.EscapeString(primary))
	out.WriteString("</strong><br><span class=\"muted\">id <code>")
	out.WriteString(html.EscapeString(item.AuthID))
	out.WriteString("</code></span>")
	if item.Name != "" && item.Name != primary {
		out.WriteString("<br><span class=\"muted\">file <code>")
		out.WriteString(html.EscapeString(item.Name))
		out.WriteString("</code></span>")
	}
	if item.Email != "" && item.Email != primary {
		out.WriteString("<br><span class=\"muted\">")
		out.WriteString(html.EscapeString(item.Email))
		out.WriteString("</span>")
	}
}

func writeAttemptCell(out *bytes.Buffer, item *authState) {
	if item.LastAttemptAt.IsZero() {
		out.WriteString("<span class=\"muted\">never</span>")
		return
	}
	out.WriteString(html.EscapeString(formatTime(item.LastAttemptAt)))
	if item.LastAttemptSource != "" {
		out.WriteString("<br><span class=\"muted\">source <code>")
		out.WriteString(html.EscapeString(item.LastAttemptSource))
		out.WriteString("</code></span>")
	}
	if item.LastStatusCode != 0 || item.LastDurationMs != 0 {
		out.WriteString("<br><span class=\"muted\">status ")
		if item.LastStatusCode != 0 {
			out.WriteString(fmt.Sprintf("%d", item.LastStatusCode))
		} else {
			out.WriteString("unknown")
		}
		out.WriteString(" &middot; ")
		out.WriteString(html.EscapeString((time.Duration(item.LastDurationMs) * time.Millisecond).String()))
		out.WriteString("</span>")
	}
	if item.ConsecutiveFailures > 0 {
		out.WriteString("<br><span class=\"badge err\">failures ")
		out.WriteString(fmt.Sprintf("%d", item.ConsecutiveFailures))
		out.WriteString("</span>")
	}
}

func writeQuotaCell(out *bytes.Buffer, item *authState) {
	if item.Quota == nil {
		out.WriteString("<span class=\"muted\">no measurement yet</span>")
		return
	}
	q := item.Quota
	if q.WindowSource != "" {
		out.WriteString("<code>")
		out.WriteString(html.EscapeString(q.WindowSource))
		out.WriteString("</code><br>")
	}
	if q.WindowMinutes > 0 {
		out.WriteString(fmt.Sprintf("%d min", q.WindowMinutes))
		if q.UsedPercent != nil {
			out.WriteString(fmt.Sprintf(" &middot; used %g%%", *q.UsedPercent))
		}
		out.WriteString("<br>")
	}
	if !q.ResetAt.IsZero() {
		out.WriteString("reset ")
		out.WriteString(html.EscapeString(formatTime(q.ResetAt)))
		out.WriteString("<br>")
	}
	if q.ActiveLimit != "" {
		out.WriteString("<span class=\"muted\">active_limit=<code>")
		out.WriteString(html.EscapeString(q.ActiveLimit))
		out.WriteString("</code></span>")
	}
	if q.PlanType != "" {
		out.WriteString("<br><span class=\"muted\">plan=<code>")
		out.WriteString(html.EscapeString(q.PlanType))
		out.WriteString("</code></span>")
	}
	if q.SecondaryMinutes > 0 {
		out.WriteString("<br><span class=\"muted\">secondary ")
		out.WriteString(fmt.Sprintf("%d min", q.SecondaryMinutes))
		if q.SecondaryUsedPct != nil {
			out.WriteString(fmt.Sprintf(" used %g%%", *q.SecondaryUsedPct))
		}
		if !q.SecondaryResetAt.IsZero() {
			out.WriteString(" reset ")
			out.WriteString(html.EscapeString(formatTime(q.SecondaryResetAt)))
		}
		out.WriteString("</span>")
	}
	if q.OtherWindowSummary != "" {
		out.WriteString("<br><span class=\"muted\">")
		out.WriteString(html.EscapeString(q.OtherWindowSummary))
		out.WriteString("</span>")
	}
}

func writeMessagesCell(out *bytes.Buffer, item *authState) {
	wrote := false
	if item.ParkReason != "" {
		out.WriteString("<div class=\"warning\"><strong>Parked:</strong> ")
		out.WriteString(html.EscapeString(item.ParkReason))
		out.WriteString("</div>")
		wrote = true
	} else if item.LastWarning != "" {
		out.WriteString("<div class=\"warning\">")
		out.WriteString(html.EscapeString(item.LastWarning))
		out.WriteString("</div>")
		wrote = true
	}
	if item.LastError != "" {
		out.WriteString("<div class=\"error\"><strong>Error:</strong> ")
		out.WriteString(html.EscapeString(item.LastError))
		if !item.LastErrorAt.IsZero() {
			out.WriteString(" <span class=\"muted\">(")
			out.WriteString(html.EscapeString(formatTime(item.LastErrorAt)))
			out.WriteString(")</span>")
		}
		out.WriteString("</div>")
		wrote = true
	}
	if !wrote {
		out.WriteString("<span class=\"muted\">none</span>")
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}
