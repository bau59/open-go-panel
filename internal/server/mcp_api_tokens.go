package server

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bau59/open-go-panel/internal/mcpaccess"
)

func registerMCPAPITokenRoutes(mux *http.ServeMux, sessions *sessionStore, cfg Config, grants *mcpaccess.Store) {
	mux.Handle("POST /apps/{id}/chatgpt/api-token-create", requireAuth(sessions, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, "invalid application", 400)
			return
		}
		if _, err := cfg.Apps.Get(id); err != nil {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", 400)
			return
		}
		mode := r.PostForm.Get("mode")
		if (mode == "root" || mode == "sudo") && r.PostForm.Get("confirm") != "1" {
			http.Error(w, "confirm elevated terminal access", 400)
			return
		}
		var expires int64
		switch days := r.PostForm.Get("expires"); days {
		case "30", "90", "365":
			n, _ := strconv.Atoi(days)
			expires = time.Now().AddDate(0, 0, n).Unix()
		case "never":
		default:
			http.Error(w, "invalid expiration", 400)
			return
		}
		mcpSettingsMu.Lock()
		defer mcpSettingsMu.Unlock()
		c, err := grants.Connection(r.Context(), id)
		if err != nil || c.RevokedAt != 0 {
			http.Error(w, "enable MCP access first", 400)
			return
		}
		t, token, err := grants.CreateAPIToken(r.Context(), id, r.PostForm.Get("name"), mode, expires)
		if err != nil {
			http.Error(w, "unable to create API token: "+err.Error(), 400)
			return
		}
		// No redirect containing the token, no database plaintext, no HTMX history.
		writeHTML(w, cfg.Logger, 200, pageHead("API token created")+"<body>"+appHeader("apps")+fmt.Sprintf(
			`<main class="shell"><section class="panel panel-pad"><h1>API token created</h1><p>%s — %s</p>
            <p class="note">Copy this token now. It cannot be displayed again. Treat it as a password.</p>
            <label>MCP URL<input readonly value="%s" onclick="this.select()"></label>
            <label for="mcp-new-token">Bearer token</label><div class="mcp-copy-row"><input id="mcp-new-token" readonly autocomplete="off" spellcheck="false" value="%s" onclick="this.select()"><button type="button" class="secondary" onclick="navigator.clipboard.writeText(document.getElementById('mcp-new-token').value)">Copy token</button></div>
            <p class="note">Configure the client to send Authorization: Bearer &lt;token&gt;.</p><a class="button" hx-boost="false" href="/apps/%d#chatgpt-access">Back to MCP access</a></section></main></body></html>`,
			html.EscapeString(t.Name), html.EscapeString(t.Mode), html.EscapeString(c.Resource), html.EscapeString(token), id))
	})))
}

func mcpAPITokenBlock(ctx context.Context, grants *mcpaccess.Store, c mcpaccess.Connection) string {
	var out strings.Builder
	fmt.Fprintf(&out, `<div class="mcp-network-form"><h3>API tokens</h3><p class="note">Use the MCP URL above with an Authorization: Bearer header. Tokens are independent of ChatGPT OAuth and shown only once.</p>
    <form method="post" action="/apps/%d/chatgpt/api-token-create" hx-boost="false">
    <label>Name<input name="name" required maxlength="120" placeholder="Claude Code"></label>
    <label>Terminal access<select name="mode"><option value="user">Project user</option><option value="sudo">Project user with system sudo</option><option value="root">Server administrator (root)</option></select></label>
    <label>Expiration<select name="expires"><option value="30">30 days</option><option value="90">90 days</option><option value="365">365 days</option><option value="never">No expiration</option></select></label>
    <p class="note">Terminal uses host permissions and network; sudo follows the existing sudoers policy. Root has unrestricted server access.</p>
    <label><input type="checkbox" name="confirm" value="1"> I authorize elevated access if selected</label>
    <button class="button">Create token</button></form>`, c.AppID)
	tokens, err := grants.ListAPITokens(ctx, c.AppID)
	if err != nil {
		return out.String() + `<p class="alert">Unable to load API tokens.</p></div>`
	}
	if len(tokens) == 0 {
		return out.String() + `<p class="note">No API tokens.</p></div>`
	}
	out.WriteString(`<div class="table-scroll"><table data-no-pager="1"><thead><tr><th>Name</th><th>Mode</th><th>Expiration (UTC)</th><th>Last used (UTC)</th><th>Status</th><th>Action</th></tr></thead><tbody>`)
	timestamp := func(value int64, fallback string) string {
		if value == 0 {
			return fallback
		}
		return time.Unix(value, 0).UTC().Format("2006-01-02 15:04")
	}
	for _, t := range tokens {
		status := "Active"
		if t.RevokedAt != 0 {
			status = "Revoked"
		} else if t.ExpiresAt != 0 && t.ExpiresAt <= time.Now().Unix() {
			status = "Expired"
		}
		fmt.Fprintf(&out, `<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>`, html.EscapeString(t.Name), html.EscapeString(t.Mode), timestamp(t.ExpiresAt, "Never"), timestamp(t.LastSuccessAt, "—"), status)
		if t.RevokedAt == 0 {
			fmt.Fprintf(&out, `<form method="post" action="/apps/%d/chatgpt/api-token-revoke" onsubmit="return confirm('Revoke this token and stop its terminal sessions?')"><input type="hidden" name="token_id" value="%s"><button class="danger compact-action">Revoke</button></form>`, c.AppID, html.EscapeString(t.ID))
		}
		out.WriteString("</td></tr>")
	}
	out.WriteString("</tbody></table></div></div>")
	return out.String()
}
