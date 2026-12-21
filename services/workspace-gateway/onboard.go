package main

// Self-service onboarding under /quark8s/settings: an SSO user with no workspace creates one (one per user, WORKSPACE_CAP
// overall), and Open takes any browser of a user straight to their Quark (quarkd has no login: SSO at the edge is the only
// authentication). Desktop and phone app pairing (APP_WORKSPACE_HOST) is not available with Quark yet.

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	provisionTimeout = 10 * time.Minute
	// A "creating" record older than this is a provisioning run that died with its replica; let the user retry.
	staleCreate = provisionTimeout + time.Minute
)

// settingsSide is the sidebar of the settings and advanced pages: the numbered setup steps, then the advanced and
// admin sections. Links carry the page path so they work from either page (and from a form's POST result).
const settingsSide = `
<div class="layout">
<aside class="side">
<div class="user"><div class="avatar" aria-hidden="true">{{.Initial}}</div><div><b>{{.Email}}</b><span>Your personal settings</span></div></div>
<nav aria-label="Settings">
<a href="/quark8s/dashboard">Dashboard</a>
<h3>Setup</h3>
<a href="/quark8s/settings#workspace"><span class="step">1</span>Workspace{{if .Multiple}}s{{end}}{{if eq .Status "ready"}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>
<a href="/quark8s/settings#github"><span class="step">2</span>GitHub{{if .GitHubLogin}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>
<a href="/quark8s/settings#git"><span class="step">3</span>Git identity{{if .GitSaved}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>
{{if .Bob}}<a href="/quark8s/settings#bob"><span class="step">4</span>Bob{{if not .BobKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>{{end}}
{{if .Kiro}}<a href="/quark8s/settings#kiro"><span class="step">5</span>Kiro{{if not .KiroKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>{{end}}
{{if .OpenRouter}}<a href="/quark8s/settings#openrouter"><span class="step">6</span>OpenRouter{{if not .OpenRouterKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>{{end}}
{{if .Anthropic}}<a href="/quark8s/settings#anthropic"><span class="step">7</span>Claude{{if not .AnthropicKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>{{end}}
{{if .OpenAI}}<a href="/quark8s/settings#openai"><span class="step">8</span>Codex{{if not .OpenAIKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}</a>{{end}}
{{if and .Idle (eq .Status "ready")}}<a href="/quark8s/settings#idle">Idle pause</a>{{end}}
{{if .Advanced}}<h3>Advanced settings</h3>
{{if .SSHNav}}<a href="/quark8s/settings/advanced#ssh">SSH</a>{{end}}
{{if .AppPairing}}<a href="/quark8s/settings/advanced#apps">Pair mobile app</a>{{end}}
<a href="/quark8s/settings/advanced#new-workspace">New workspace</a>
<a href="/quark8s/settings/advanced#personas">Persona rules</a>
{{if .GitHubInstallURL}}<a href="/quark8s/settings/advanced#repo-access">Repository access</a>{{end}}{{end}}
{{if .Admin}}<h3>Admin</h3><a href="/quark8s/admin">Workspaces dashboard</a><a href="/quark8s/admin/resources">Resources</a><a href="/quark8s/admin/groups">Groups</a>{{end}}
</nav>
</aside>
<div>
{{if .Error}}<div class="flash err" role="alert">{{.Error}}</div>{{end}}
{{if .Notice}}<div class="flash ok" role="status">{{.Notice}}</div>{{end}}
{{if .CurrentExtra}}<div class="flash ok" role="status">This browser shows your workspace <b>{{.CurrentExtra}}</b>, not your main one.
<form class="inline" method="post" action="/quark8s/workspaces/open"><input type="hidden" name="name" value=""><button class="btn" style="padding:2px 10px;font-size:12px">Back to main workspace</button></form></div>{{end}}
`

// wsTableCSS is the table layout of the settings page's workspaces and the advanced page's persona rules.
const wsTableCSS = `
table.ws{width:100%;border-collapse:collapse}table.ws th,table.ws td{text-align:left;padding:8px;border-bottom:1px solid var(--border-muted);vertical-align:middle}
table.ws th{color:var(--fg-muted);font-weight:600;font-size:12px}table.ws tr:last-child td{border-bottom:0}
table.ws .act{text-align:right}table.ws .nw{white-space:nowrap}table.ws .btn{padding:2px 10px;font-size:12px}
`

// onboardPage is /quark8s/settings: the setup steps in the order a new user follows them.
var onboardPage = template.Must(template.New("p").Parse(pageHead + `<title>Settings · quark8s</title>
{{if .Refresh}}<meta http-equiv="refresh" content="3">{{end}}
<style>` + wsTableCSS + `
.pill.updating{color:var(--attention)}.pill.updating::before{animation:pulse 1.2s ease-in-out infinite}
</style>{{.Nav}}` + settingsSide + `
<h1>Settings</h1>
<section id="workspace">
<h2><span class="step">1</span>Your workspace{{if .Multiple}}s{{end}}{{if eq .Status "ready"}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Required</span></h2>
{{if eq .Status ""}}
<p class="desc">You don't have a workspace yet.</p><a class="btn primary" href="/quark8s/setup">Create my workspace</a>
{{else if eq .Status "creating"}}
<div class="box"><p class="row"><span class="pill creating">Creating</span> <span class="mono">{{.Ref}}</span></p>
<p class="muted" role="status">This takes about a minute; the page refreshes by itself. Connect GitHub meanwhile.</p></div>
{{else if eq .Status "updating"}}
<div class="box"><p class="row"><span class="pill creating">Updating</span> <span class="mono">{{.Ref}}</span></p>
<p class="muted" role="status">{{.Detail}}. Your files are kept; the page refreshes by itself.</p></div>
{{else if eq .Status "failed"}}
<div class="box"><p class="row"><span class="pill failed">Failed</span> <span class="mono">{{.Ref}}</span></p>
<p>Creating your workspace failed.</p>
<form method="post" action="/quark8s/create"><input type="hidden" name="orchestrator" value="{{or .Orchestrator "quark"}}"><button class="btn primary">Try again</button></form></div>
{{else}}
<div class="box">
<table class="ws">
<thead><tr><th scope="col">Name</th><th scope="col">Persona</th><th scope="col">Version</th><th scope="col">Status</th><th scope="col" class="act">Actions</th></tr></thead>
<tbody>
{{range .Workspaces}}<tr>
<td><b class="nw">{{.Label}}</b>{{if .Current}}<span class="tag nw">this browser</span>{{end}}<br><span class="mono muted">{{.Ref}}</span></td>
<td>{{.Persona}}<br><b>{{.UIName}}</b>{{if and $.Updates .Latest (eq .Status "ready")}}` + switchForm + `{{end}}</td>
<td class="nw"><span class="mono">{{or .Version "-"}}</span>{{if .Update}}<br><a class="small" href="{{.UpdateLink}}">update available</a>{{end}}</td>
<td class="nw"><span class="pill {{.Status}}">{{.StatusLabel}}</span>{{if .Detail}}<br><span class="muted small">{{.Detail}}</span>{{end}}</td>
<td class="act nw">{{if eq .Status "ready"}}<a class="btn primary" href="{{.Open}}" target="_blank" rel="noopener" aria-label="Open {{.Label}} (opens in a new tab)">Open {{.UIName}} <span aria-hidden="true">↗</span></a>{{end}}
{{if .Name}}<form class="inline" method="post" action="/quark8s/workspaces/delete#workspace"><input type="hidden" name="name" value="{{.Name}}">
<button class="btn danger" onclick="return confirm('Delete {{.Name}} and all its files?')">Delete</button></form>{{end}}</td>
</tr>
{{end}}</tbody></table>
<p class="muted small">{{if .Multiple}}This browser shows one workspace at a time: opening another switches every quark8s tab
in it. Open one in another browser profile to use two side by side.{{end}}</p>
</div>
{{end}}
</section>

<section id="github">
<h2><span class="step">2</span>GitHub{{if .GitHubLogin}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Required</span></h2>
<p class="desc">Lets <code>git</code> and <code>gh</code> in your workspace act as you. The token stays outside the workspace.</p>
{{if not .GitHub}}<div class="box row"><span class="muted">GitHub isn't set up on this quark8s yet.</span>{{if .Admin}}<a class="btn primary" href="/quark8s/admin/github" style="margin-left:auto">Set up GitHub App</a>{{end}}</div>
{{else if .Status}}<div class="box row">{{if .GitHubLogin}}<span class="pill ready">Connected</span> <span>as <b>{{.GitHubLogin}}</b></span>
<a class="btn" href="/quark8s/github/connect" style="margin-left:auto">Reconnect</a>{{else}}<span class="muted">Not connected.</span>
<a class="btn primary" href="/quark8s/github/connect" style="margin-left:auto">Connect GitHub</a>{{end}}</div>
{{else}}<div class="box muted">Create your workspace first.</div>{{end}}
</section>

<section id="git">
<h2><span class="step">3</span>Git identity{{if .GitSaved}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Required</span></h2>
{{if eq .Status "ready"}}
<p class="desc">Name and email on the commits you make in your workspace.{{if not .GitSaved}} Not saved yet: suggested from your
GitHub account (connect GitHub for its noreply address).{{end}}</p>
<div class="box"><form method="post" action="/quark8s/git#git">
<div class="field"><label for="gitname">Name</label><input id="gitname" name="name" value="{{.GitName}}" required maxlength="100" autocomplete="name"></div>
<div class="field"><label for="gitemail">Email</label><input id="gitemail" name="email" type="email" value="{{.GitEmail}}" required maxlength="254" autocomplete="email"></div>
<button class="btn primary">Save</button></form></div>
{{else}}
<p class="desc">Name and email on the commits you make in your workspace.</p>
<div class="box muted">Available once your workspace is ready.</div>
{{end}}
</section>

{{if .Bob}}
<section id="bob">
<h2><span class="step">4</span>Bob API key{{if not .BobKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">If your workspace includes Bob, run <code>bob</code> to review its terms and use your own API key. Create a key in the Bob web portal
(<a href="https://bob.ibm.com/admin/apikeys" target="_blank" rel="noopener noreferrer" aria-label="bob.ibm.com API keys (opens in a new tab)">bob.ibm.com/admin/apikeys&nbsp;↗</a>)
with <b>Scope: Inference</b>. It is stored encrypted and never enters your workspace: egress adds it to Bob's requests.
It is not shown again.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .BobKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.BobKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/bob#bob">
<div class="field"><label for="bobkey">API key</label><input id="bobkey" name="key" type="password" required maxlength="512" autocomplete="off"></div>
<button class="btn primary">{{if .BobKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .BobKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">bob can no longer reach the Bob API until you save a new one.</span></span>
<form method="post" action="/quark8s/bob#bob" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .OpenRouter}}
<section id="openrouter">
<h2><span class="step">6</span>OpenRouter API key{{if not .OpenRouterKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an OpenRouter API key (<a href="https://openrouter.ai/settings/keys" target="_blank" rel="noopener noreferrer" aria-label="openrouter.ai API keys (opens in a new tab)">openrouter.ai/settings/keys&nbsp;↗</a>)
for Paperclip and any OpenRouter-compatible CLI or script in your workspace (such as Pi or Codex). It is stored encrypted and never enters your workspace: egress replaces the <code>Authorization: Bearer</code> header on <code>openrouter.ai</code> requests, so set any non-empty placeholder value (for example <code>sk-or-placeholder</code>) in Paperclip or <code>OPENROUTER_API_KEY</code>. It is not shown again.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .OpenRouterKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.OpenRouterKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/openrouter#openrouter">
<div class="field"><label for="openrouterkey">API key</label><input id="openrouterkey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="sk-or-v1-…"></div>
<button class="btn primary">{{if .OpenRouterKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .OpenRouterKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">Egress stops injecting an OpenRouter key on openrouter.ai requests.</span></span>
<form method="post" action="/quark8s/openrouter#openrouter" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .Kiro}}
<section id="kiro">
<h2><span class="step">5</span>Kiro API key{{if not .KiroKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an API key and <code>kiro-cli</code> (and Kiro in Quark) signs in with it,
no <code>kiro-cli login</code> needed. Create a key in the Kiro web portal
(<a href="https://app.kiro.dev" target="_blank" rel="noopener noreferrer" aria-label="app.kiro.dev (opens in a new tab)">app.kiro.dev&nbsp;↗</a>, API Keys).
Keys need Kiro Pro or higher; on a subscription your company manages, its Kiro admin turns them on. Use is billed to
your Kiro subscription. The key is stored encrypted and never enters your workspace: egress adds it to Kiro's requests.
It is not shown again. If you already signed in with <code>kiro-cli login</code>, that sign-in wins; run
<code>kiro-cli logout</code> to use the key.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .KiroKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.KiroKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/kiro#kiro">
<div class="field"><label for="kirokey">API key</label><input id="kirokey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="ksk_…"></div>
<button class="btn primary">{{if .KiroKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .KiroKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">kiro-cli goes back to asking you to sign in with kiro-cli login.</span></span>
<form method="post" action="/quark8s/kiro#kiro" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .OpenRouter}}
<section id="openrouter">
<h2><span class="step">6</span>OpenRouter API key{{if not .OpenRouterKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an OpenRouter API key (<a href="https://openrouter.ai/settings/keys" target="_blank" rel="noopener noreferrer" aria-label="openrouter.ai API keys (opens in a new tab)">openrouter.ai/settings/keys&nbsp;↗</a>)
for Paperclip and any OpenRouter-compatible CLI or script in your workspace (such as Pi or Codex). It is stored encrypted and never enters your workspace: egress replaces the <code>Authorization: Bearer</code> header on <code>openrouter.ai</code> requests, so set any non-empty placeholder value (for example <code>sk-or-placeholder</code>) in Paperclip or <code>OPENROUTER_API_KEY</code>. It is not shown again.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .OpenRouterKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.OpenRouterKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/openrouter#openrouter">
<div class="field"><label for="openrouterkey">API key</label><input id="openrouterkey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="sk-or-v1-…"></div>
<button class="btn primary">{{if .OpenRouterKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .OpenRouterKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">Egress stops injecting an OpenRouter key on openrouter.ai requests.</span></span>
<form method="post" action="/quark8s/openrouter#openrouter" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .Anthropic}}
<section id="anthropic">
<h2><span class="step">7</span>Claude (Anthropic) API key{{if not .AnthropicKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an Anthropic API key (<a href="https://console.anthropic.com/settings/keys" target="_blank" rel="noopener noreferrer" aria-label="console.anthropic.com API keys (opens in a new tab)">console.anthropic.com/settings/keys&nbsp;↗</a>)
so <code>claude</code> (and Claude in Quark, T3 Code and Paperclip) uses it across your workspaces. It is stored encrypted and never enters your workspace: egress replaces the <code>x-api-key</code> header on <code>api.anthropic.com</code> requests. It is not shown again.
<b>Using a Claude subscription (Pro, Max or Team)?</b> Subscriptions cannot be connected here — sign in inside your workspace with <code>claude auth login</code> instead. Workspaces with a Bedrock grant keep using Bedrock unless you override it.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .AnthropicKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.AnthropicKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/anthropic#anthropic">
<div class="field"><label for="anthropickey">API key</label><input id="anthropickey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="sk-ant-…"></div>
<button class="btn primary">{{if .AnthropicKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .AnthropicKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">Egress stops injecting an Anthropic API key on api.anthropic.com requests.</span></span>
<form method="post" action="/quark8s/anthropic#anthropic" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .OpenAI}}
<section id="openai">
<h2><span class="step">8</span>Codex (OpenAI) API key{{if not .OpenAIKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an OpenAI API key (<a href="https://platform.openai.com/api-keys" target="_blank" rel="noopener noreferrer" aria-label="platform.openai.com API keys (opens in a new tab)">platform.openai.com/api-keys&nbsp;↗</a>)
so <code>codex</code> (and Codex in Quark, T3 Code and Paperclip) uses it across your workspaces. It is stored encrypted and never enters your workspace: egress replaces the <code>Authorization: Bearer</code> header on <code>api.openai.com</code> requests. It is not shown again.
<b>Using a ChatGPT subscription (Plus, Pro or Team)?</b> Subscriptions cannot be connected here — sign in inside your workspace with <code>codex login --device-auth</code> instead.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .OpenAIKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.OpenAIKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/openai#openai">
<div class="field"><label for="openaikey">API key</label><input id="openaikey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="sk-proj-…"></div>
<button class="btn primary">{{if .OpenAIKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .OpenAIKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">Egress stops injecting an OpenAI API key on api.openai.com requests.</span></span>
<form method="post" action="/quark8s/openai#openai" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if and .Idle (eq .Status "ready")}}
<section id="idle">
<h2>Idle pause</h2>
<p class="desc">Your workspace pauses after this long without agent activity. A run waiting
for your approval or answer counts as idle. Opening it resumes it in a few seconds, as you left it; an open tab
resumes it too. It wakes by itself for scheduled tasks in the active orchestrator.</p>
<div class="box"><form method="post" action="/quark8s/idle#idle">
<div class="field"><label for="idletimeout">Pause after</label><select id="idletimeout" name="timeout">
{{range .IdleChoices}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select></div>
<button class="btn primary">Save</button>
{{if not .IdlePaused.IsZero}}<span class="muted small">Last paused {{.IdlePaused.UTC.Format "2006-01-02 15:04 UTC"}}</span>{{end}}
</form></div>
</section>
{{end}}
</div></div>` + pageEnd))

// advancedPage is /quark8s/settings/advanced (admins only, isAdmin): ways into the workspace
// from your own devices.
var advancedPage = template.Must(template.New("a").Funcs(template.FuncMap{"inc": func(i int) int { return i + 1 }}).Parse(pageHead + `<title>Advanced settings · quark8s</title>
<style>` + wsTableCSS + choiceCSS + `</style>{{.Nav}}` + settingsSide + `
<h1>Advanced settings</h1>
{{if .AppPairing}}
<section id="apps">
<h2>Pair mobile app</h2>
<p class="desc">Use your workspace from the Quark app on your phone, or Quark on your computer.</p>
<div class="box">
{{if ne .Status "ready"}}<p class="muted">Available once your workspace is ready.</p>
{{else if .DesktopLink}}
<div class="pair">
<div class="qr">{{.DesktopQR}}</div>
<div class="steps">
<ol>
<li><b>Phone:</b> scan this code with the Quark app.</li>
<li><b>Desktop:</b> in Quark, choose <b>Add environment</b> and paste the link below.</li>
</ol>
<div class="field"><label for="pairlink">Pairing link</label>
<div class="row"><input id="pairlink" readonly value="{{.DesktopLink}}" class="mono" onfocus="this.select()">
<button type="button" class="btn" onclick="navigator.clipboard.writeText(document.getElementById('pairlink').value).then(()=>{this.textContent='Copied'})">Copy</button></div></div>
<p class="muted small">It works once and expires in 2 minutes.</p>
<form method="post" action="/quark8s/pair-desktop#apps"><button class="btn">Get a new code</button></form>
</div></div>
{{else}}
<p class="muted">Get a one-time pairing code (QR and link), valid for 2 minutes.</p>
<form method="post" action="/quark8s/pair-desktop#apps"><button class="btn primary">Get a pairing code</button></form>
{{end}}
</div>
</section>
{{end}}

{{if .SSHShown}}
<section id="ssh">
<h2>SSH</h2>
{{if .SSHDenied}}<div class="box muted">{{.SSHDenied}}</div>
{{else if or (eq .Status "") (eq .Status "ready")}}
<p class="desc">Connect a terminal or editor (VS Code Remote-SSH, <code>scp</code>) to your workspace{{if eq .SSHMode "vpn"}}, from the VPN{{else if eq .SSHMode "tailscale"}}, over Tailscale{{end}}.</p>
{{if .SSHConfig}}<div class="box">
<p><b>Once:</b> add this to <code>~/.ssh/config</code> on your computer.</p>
<pre class="mono">{{.SSHConfig}}</pre>
<p><b>Then:</b> {{range $i, $n := .SSHNames}}{{if $i}} or {{end}}<code>ssh {{$n}}.quark8s</code>{{end}}. A paused workspace takes up to a minute to answer.
Open quark8s in your browser at least once a day, or SSH stops until you do.</p>
</div>{{end}}
<p class="desc">These public keys may connect. quark8s manages <code>~/.ssh/authorized_keys</code> in your workspace. A key added while it is paused works about a minute after it wakes.</p>
<div class="box">
{{if eq .Status "ready"}}<p class="row">
{{if .SSHKeysPending}}<span class="pill creating">Sync pending on wake</span>{{else if gt .SSHKeysCount 0}}<span class="pill ready">{{.SSHKeysCount}} active key(s)</span>{{else}}<span class="muted">No SSH keys synced yet.</span>{{end}}
{{if not .SSHKeysSyncAt.IsZero}}<span class="muted small">Last synced {{.SSHKeysSyncAt.UTC.Format "2006-01-02 15:04 UTC"}}</span>{{end}}
</p>{{end}}
<form method="post" action="/quark8s/ssh-keys#ssh">
<label class="check"><input type="checkbox" name="github_pull" value="1"{{if .SSHGitHubPull}} checked{{end}}>
Automatically pull public SSH keys from my connected GitHub account{{if .GitHubLogin}} (<b>{{.GitHubLogin}}</b>){{else if eq .Status ""}} (connect GitHub after creating your workspace){{else}} (<a href="/quark8s/github/connect">connect GitHub first</a>){{end}}</label>
<div class="field"><label for="sshkeys">Manual SSH public keys (optional, one per line)</label>
<textarea id="sshkeys" name="keys" class="mono" placeholder="ssh-ed25519 AAAA... alice@laptop">{{.SSHManualKeysText}}</textarea>
<p class="muted small">Allowed types: <code>ssh-ed25519</code>, <code>ecdsa-sha2-*</code>, <code>sk-*</code>, <code>ssh-rsa</code> (&ge;2048-bit). Private keys and <code>authorized_keys</code> options (such as <code>command=</code>) are rejected.</p></div>
<div class="row">
<button class="btn primary">Save SSH keys</button>
</div>
</form>
{{if eq .Status "ready"}}<form method="post" action="/quark8s/ssh-keys/sync#ssh" style="margin-top:8px"><button class="btn">Sync now</button></form>{{end}}
{{if or .SSHManualFPs .SSHGitHubFPs}}<p class="muted small" style="margin-top:12px">
{{if .SSHManualFPs}}<b>Manual fingerprints:</b> <span class="mono">{{.SSHManualFPs}}</span><br>{{end}}
{{if .SSHGitHubFPs}}<b>GitHub fingerprints:</b> <span class="mono">{{.SSHGitHubFPs}}</span>{{end}}
</p>{{end}}
</div>
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

{{if .OpenRouter}}
<section id="openrouter">
<h2><span class="step">6</span>OpenRouter API key{{if not .OpenRouterKeySaved.IsZero}}<span class="done" role="img" aria-label="done">✓</span>{{end}}<span class="tag">Optional</span></h2>
<p class="desc">Save an OpenRouter API key (<a href="https://openrouter.ai/settings/keys" target="_blank" rel="noopener noreferrer" aria-label="openrouter.ai API keys (opens in a new tab)">openrouter.ai/settings/keys&nbsp;↗</a>)
for Paperclip and any OpenRouter-compatible CLI or script in your workspace (such as Pi or Codex). It is stored encrypted and never enters your workspace: egress replaces the <code>Authorization: Bearer</code> header on <code>openrouter.ai</code> requests, so set any non-empty placeholder value (for example <code>sk-or-placeholder</code>) in Paperclip or <code>OPENROUTER_API_KEY</code>. It is not shown again.</p>
{{if eq .Status "ready"}}
<div class="box">
{{if not .OpenRouterKeySaved.IsZero}}<p class="row"><span class="pill ready">Saved</span> <span class="muted">{{.OpenRouterKeySaved.UTC.Format "2006-01-02 15:04 UTC"}}</span></p>{{end}}
<form method="post" action="/quark8s/openrouter#openrouter">
<div class="field"><label for="openrouterkey">API key</label><input id="openrouterkey" name="key" type="password" required maxlength="512" autocomplete="off" placeholder="sk-or-v1-…"></div>
<button class="btn primary">{{if .OpenRouterKeySaved.IsZero}}Save{{else}}Replace{{end}}</button></form>
</div>
{{if not .OpenRouterKeySaved.IsZero}}<div class="box danger-zone row"><span><b>Remove key</b><br><span class="muted small">Egress stops injecting an OpenRouter key on openrouter.ai requests.</span></span>
<form method="post" action="/quark8s/openrouter#openrouter" style="margin-left:auto"><input type="hidden" name="remove" value="1">
<button class="btn danger">Remove key</button></form></div>{{end}}
{{else}}<div class="box muted">Available once your workspace is ready.</div>{{end}}
</section>
{{end}}

<section id="new-workspace">
<h2>New workspace</h2>
<p class="desc">Extra workspaces beside your main one, e.g. one per persona to test its environment. Each shares your
Bedrock quota, GitHub connection, Bob and Kiro keys, SSH keys, git identity and idle pause; its files are its own. Names are
unique across everyone, as they become hostnames.</p>
{{if .Status}}<div class="box">
<form method="post" action="/quark8s/workspaces#new-workspace">
<div class="field"><label for="wsname">Name</label><input id="wsname" name="name" class="mono" required maxlength="30"
pattern="[a-z][a-z0-9\-]{0,28}[a-z0-9]" placeholder="team-eng"></div>
` + choices + `<div class="kit"><div class="field"><label for="wspersona">Persona</label><select id="wspersona" name="persona">{{range .AllPersonas}}<option value="{{.}}">{{.}}</option>{{end}}</select></div>` + toolList + `</div>
` + createButton + `</form>
<p class="muted small">Creating takes about a minute. It shows up in <a href="/quark8s/settings#workspace">Your workspaces</a>,
where you open or delete it.</p>
</div>
{{else}}<div class="box muted">Create your main workspace first.</div>{{end}}
</section>

<section id="personas">
<h2>Persona rules</h2>
<p class="desc">Which persona a new main workspace gets, by SSO group (<code>PERSONA_GROUPS</code>). The first rule whose
group you are in wins. Admins may pick another persona when creating one. Existing workspaces keep theirs.</p>
<div class="box">
<table class="ws">
<thead><tr><th scope="col">Order</th><th scope="col">SSO group</th><th scope="col">Persona</th></tr></thead>
<tbody>
{{range $i, $r := .PersonaRules}}<tr><td>{{inc $i}}</td><td class="mono">{{$r.Group}}</td><td class="nw">{{$r.Persona}}</td></tr>
{{end}}<tr><td class="muted">{{if .PersonaRules}}else{{else}}all{{end}}</td><td class="muted">anyone else</td><td class="nw">{{.DefaultPersona}}</td></tr>
</tbody></table>
</div>
</section>
{{if .GitHubInstallURL}}
<section id="repo-access">
<h2>Repository access</h2>
<div class="box">
<p class="desc">Install the GitHub App on your account or any organization, and choose the repositories quark8s may use.
An organization you don't own may need its owner's approval. Installing only grants access: any changes quark8s makes on
GitHub are attributed to your connected GitHub account.</p>
<a class="btn" href="{{.GitHubInstallURL}}" target="_blank" rel="noopener noreferrer"
aria-label="Install GitHub App (opens in a new tab)">Install GitHub App <span aria-hidden="true">↗</span></a>
</div>
</section>{{end}}
</div></div>` + pageEnd))

// sshOn reports whether this quark8s offers SSH at all; sshDenied says whether it offers it to someone.
func (g *gateway) sshOn() bool {
	return g.sshKeys != nil && g.sshPolicy != nil && g.sshMode != "" && g.sshMode != sshDisabled
}

type onboardView struct {
	Persona, Orchestrator             string
	Selectable, Updates               bool
	Email, Status, Ref, Error, Notice string
	Detail                            string // the update step while Status is updating
	GitName, GitEmail                 string
	GitSaved                          bool
	Bob                               bool      // per-user Bob API keys are on (bob.go)
	BobKeySaved                       time.Time // zero: no key saved
	Kiro                              bool      // per-user Kiro API keys are on (kiro.go)
	KiroKeySaved                      time.Time // zero: no key saved
	OpenRouter                        bool      // per-user OpenRouter API keys are on (openrouter.go)
	OpenRouterKeySaved                time.Time // zero: no key saved
	Anthropic                         bool      // per-user Anthropic API keys are on (anthropic.go)
	AnthropicKeySaved                 time.Time // zero: no key saved
	OpenAI                            bool      // per-user OpenAI API keys are on (openai.go)
	OpenAIKeySaved                    time.Time // zero: no key saved
	Nav                               template.HTML

	DesktopLink       string         // one-time pairing link for the Quark apps
	DesktopQR         template.HTML  // DesktopLink as a QR code, for the phone app
	GitHub            bool           // a GitHub App is configured (in the browser, or by Secret)
	GitHubInstallURL  string         // "" when off or the app's slug is unknown
	GitHubLogin       string         // "" when not connected
	Initial           string         // avatar letter
	Admin             bool           // may open /quark8s/admin
	Advanced          bool           // may open /quark8s/settings/advanced (an admin)
	Workspaces        []workspaceRow // the settings page, once the main workspace is ready (workspaces.go)
	Multiple          bool           // more than one workspace: "Your workspaces"
	Refresh           bool           // reload every few seconds: a workspace is being created or updated
	AllPersonas       []string       // what an extra workspace may be created from
	PersonaRules      []personaRule  // the advanced page: PERSONA_GROUPS, in order
	DefaultPersona    string         // the advanced page: no rule matched
	CurrentExtra      string         // the extra workspace this browser is switched to (extraCookie), "" = main
	Idle              bool           // idle suspend is on (IDLE_TIMEOUT > 0)
	IdleChoices       []idleOption
	IdlePaused        time.Time // last idle suspend; zero: never
	AppPairing        bool      // APP_WORKSPACE_HOST is set
	SSHNav            bool
	SSHShown          bool
	SSHMode           sshMode
	SSHDenied         string   // why this user may not use SSH; "" when they may
	SSHConfig         string   // their ~/.ssh/config block; "" before they have a workspace
	SSHNames          []string // the hosts they can ssh to, without .quark8s
	SSHGitHubPull     bool
	SSHManualKeysText string
	SSHManualFPs      string
	SSHGitHubFPs      string
	SSHKeysCount      int
	SSHKeysSyncAt     time.Time
	SSHKeysPending    bool
}

// personaRule is one PERSONA_GROUPS pair, shown on the advanced page.
type personaRule struct{ Group, Persona string }

type idleOption struct {
	Value, Label string
	Selected     bool
}

// Same rules as the workspace endpoint (images/base/rootfs/usr/local/bin/workspace-pairing): no control
// characters or <>, no leading "-" (it would reach git as an option).
var (
	gitName  = regexp.MustCompile(`^[^\x00-\x1f\x7f<>-][^\x00-\x1f\x7f<>]{0,99}$`)
	gitEmail = regexp.MustCompile(`^[^\s<>@-][^\s<>@]{0,63}@[^\s<>@]{1,189}$`)
)

// gitIdentity is the saved identity, else a suggestion: the GitHub login and its commit noreply address, else the
// SSO address.
func gitIdentity(ws *workspace, email string) (name, mail string, saved bool) {
	if ws.GitName != "" && ws.GitEmail != "" {
		return ws.GitName, ws.GitEmail, true
	}
	login := ws.GitHubLogin
	switch {
	case login == "" || login == "(unknown)": // not connected, or the /user probe failed
	case ws.GitHubID > 0:
		return login, fmt.Sprintf("%d+%s@users.noreply.github.com", ws.GitHubID, login), false
	default: // connected before github_id was recorded; this form only links commits for pre-2017 accounts
		return login, login + "@users.noreply.github.com", false
	}
	local, _, _ := strings.Cut(email, "@")
	return local, email, false
}

// advancedRoutes are the advanced settings page and its forms. Only admins (isAdmin) reach them, and their
// handlers re-render the advanced page instead of /quark8s/settings.
var advancedRoutes = map[string]bool{
	advancedPath:             true,
	"/quark8s/pair-desktop":  true, // Quark app pairing link and QR
	"/quark8s/ssh-keys":      true,
	"/quark8s/ssh-keys/sync": true,
	"/quark8s/workspaces":    true, // create an extra workspace (extra.go)
}

// extraWorkspaceRoutes act on an existing extra workspace. Those who may use extra workspaces (mayUseExtraWorkspaces:
// admins and MULTI_WORKSPACE_GROUPS) reach them; their forms are on /quark8s/settings and the switch page.
var extraWorkspaceRoutes = map[string]bool{
	"/quark8s/workspaces/delete": true,
	"/quark8s/workspaces/open":   true, // switch this browser to an extra workspace, or back
}

// settingsResponse carries what renderView needs from the request, so the handlers' many render calls don't pass it.
type settingsResponse struct {
	http.ResponseWriter
	admin        bool   // the user is an admin (isAdmin): advanced and admin links, persona select
	extras       bool   // the user may use extra workspaces (mayUseExtraWorkspaces)
	advancedPage bool   // render the advanced page, not /quark8s/settings
	currentExtra string // the extra workspace this browser is switched to, "" = main
	groups       string // the request's recorded SSO groups (storedGroups, persona.go), for the SSH switches
}

func (g *gateway) onboard(w http.ResponseWriter, r *http.Request, email string) {
	admin, extras := g.isAdmin(r), g.mayUseExtraWorkspaces(r)
	if advancedRoutes[r.URL.Path] && !admin {
		slog.Warn("advanced settings refused", "email", email, "path", r.URL.Path)
		page(w, http.StatusForbidden, "Advanced settings are for admins only.")
		return
	}
	if extraWorkspaceRoutes[r.URL.Path] && !extras {
		slog.Warn("extra workspaces refused", "email", email, "path", r.URL.Path)
		page(w, http.StatusForbidden, "Extra workspaces are not available to you.")
		return
	}
	current := ""
	if extras { // readyExtra ignores the cookie for anyone else
		current = currentExtra(r)
	}
	w = settingsResponse{w, admin, extras, advancedRoutes[r.URL.Path], current,
		g.storedGroups(r)}
	switch {
	case (r.URL.Path == setupPath || r.URL.Path == settingsPath || r.URL.Path == dashboardPath) && r.Method == http.MethodGet && !noticeAcked(r):
		showFirstVisitNotice(w)
	case r.URL.Path == "/quark8s/notice" && r.Method == http.MethodPost && sameOrigin(r):
		g.ackNotice(w, r, email)
	case (r.URL.Path == settingsPath || r.URL.Path == advancedPath) && r.Method == http.MethodGet:
		ws, err := g.reg.Lookup(r.Context(), email)
		g.noteGroups(ws, r)
		g.noteSSOSeen(ws)
		if err == nil {
			g.noteVisitor(ws, email, r)
		}
		g.render(w, email, ws, errText(err, "Looking up your workspace failed. Reload to try again."))
	case strings.HasPrefix(r.URL.Path, "/quark8s/static/") && r.Method == http.MethodGet:
		productFiles.ServeHTTP(w, r)
	case r.URL.Path == setupPath && r.Method == http.MethodGet:
		ws, err := g.reg.Lookup(r.Context(), email)
		if err != nil {
			page(w, http.StatusServiceUnavailable, "Could not look up your workspace.")
			return
		}
		if ws != nil {
			http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
			return
		}
		g.noteVisitor(nil, email, r)
		g.renderSetup(w, r, email, "")
	case r.URL.Path == orchestratorPath && r.Method == http.MethodPost && sameOrigin(r):
		g.switchOrchestrator(w, r, email)
	case r.URL.Path == switchPath && r.Method == http.MethodGet:
		g.switchWorkspace(w, r, email)
	case r.URL.Path == dashboardPath && r.Method == http.MethodGet:
		g.dashboard(w, r, email)
	case r.URL.Path == updatePath && r.Method == http.MethodGet:
		g.updateConfirm(w, r, email)
	case r.URL.Path == updatePath && r.Method == http.MethodPost && sameOrigin(r):
		g.startUpdate(w, r, email)
	case r.URL.Path == "/quark8s/create" && r.Method == http.MethodPost && sameOrigin(r):
		g.create(w, r, email)
	case r.URL.Path == "/quark8s/pair" && r.Method == http.MethodPost && sameOrigin(r):
		g.pairBrowser(w, r, email)
	case r.URL.Path == "/quark8s/pair-desktop" && r.Method == http.MethodPost && sameOrigin(r) && g.appHost != "":
		g.pairDesktop(w, r, email)
	case r.URL.Path == "/quark8s/git" && r.Method == http.MethodPost && sameOrigin(r):
		g.saveGitIdentity(w, r, email)
	case r.URL.Path == "/quark8s/bob" && r.Method == http.MethodPost && sameOrigin(r) && g.bob != nil:
		g.saveBobKey(w, r, email)
	case r.URL.Path == "/quark8s/kiro" && r.Method == http.MethodPost && sameOrigin(r) && g.kiro != nil:
		g.saveKiroKey(w, r, email)
	case r.URL.Path == "/quark8s/openrouter" && r.Method == http.MethodPost && sameOrigin(r) && g.openrouter != nil:
		g.saveOpenRouterKey(w, r, email)
	case r.URL.Path == "/quark8s/anthropic" && r.Method == http.MethodPost && sameOrigin(r) && g.anthropic != nil:
		g.saveAnthropicKey(w, r, email)
	case r.URL.Path == "/quark8s/openai" && r.Method == http.MethodPost && sameOrigin(r) && g.openai != nil:
		g.saveOpenAIKey(w, r, email)
	case r.URL.Path == "/quark8s/idle" && r.Method == http.MethodPost && sameOrigin(r) && g.idle != nil:
		g.saveIdleTimeout(w, r, email)
	case r.URL.Path == "/quark8s/ssh-keys" && r.Method == http.MethodPost && sameOrigin(r) && g.sshOn():
		g.saveSSHKeys(w, r, email)
	case r.URL.Path == "/quark8s/ssh-keys/sync" && r.Method == http.MethodPost && sameOrigin(r) && g.sshOn():
		g.syncSSHKeysNow(w, r, email)
	case r.URL.Path == "/quark8s/workspaces" && r.Method == http.MethodPost && sameOrigin(r):
		g.createExtra(w, r, email)
	case r.URL.Path == "/quark8s/workspaces/delete" && r.Method == http.MethodPost && sameOrigin(r):
		g.deleteExtra(w, r, email)
	case r.URL.Path == "/quark8s/workspaces/open" && r.Method == http.MethodPost && sameOrigin(r):
		g.openExtra(w, r, email)
	case r.Method == http.MethodPost:
		page(w, http.StatusForbidden, "Cross-origin request refused.")
	default:
		page(w, http.StatusNotFound, "Not found.")
	}
}

// sameOrigin is the CSRF check for the POST forms: browsers always send Origin on POST.
func sameOrigin(r *http.Request) bool {
	u, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && u.Host != "" && u.Host == r.Host
}

func errText(err error, msg string) string {
	if err != nil {
		slog.Error("onboard", "err", err)
		return msg
	}
	return ""
}

func (g *gateway) render(w http.ResponseWriter, email string, ws *workspace, errMsg string) {
	g.renderNotice(w, email, ws, errMsg, "")
}

func (g *gateway) renderNotice(w http.ResponseWriter, email string, ws *workspace, errMsg, notice string) {
	g.renderView(w, email, ws, onboardView{Error: errMsg, Notice: notice})
}

func (g *gateway) renderView(w http.ResponseWriter, email string, ws *workspace, v onboardView) {
	sr, _ := w.(settingsResponse)
	v.Email, v.Advanced, v.CurrentExtra = email, sr.admin, sr.currentExtra
	v.AppPairing, v.SSHMode = g.appHost != "" && (ws == nil || ws.Orchestrator == "" || ws.Orchestrator == "quark"), g.sshMode
	v.SSHNav = g.sshOn() && sr.admin
	if v.SSHShown = v.SSHNav && sr.advancedPage; v.SSHShown {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		v.SSHDenied = g.sshDenied(ctx, ws, sr.groups)
		cancel()
		if ws != nil && g.sshHost != "" {
			v.SSHConfig = fmt.Sprintf("Host *%s\n  User dev\n  ProxyJump %s@%s:%s", sshHostSuffix, ws.User, g.sshHost, g.sshPort)
			v.SSHNames = []string{actorName}
			v.SSHNames = append(v.SSHNames, ws.Extras...)
		}
	}
	v.Initial, v.Admin = strings.ToUpper(string([]rune(email)[:1])), g.admin != nil && sr.admin
	v.Nav = navBar(settingsPath, v.Admin, false)
	ghCtx, ghCancel := context.WithTimeout(context.Background(), 5*time.Second)
	v.GitHub, v.GitHubInstallURL = g.github.configured(ghCtx), g.github.installURL(ghCtx)
	ghCancel()
	if v.DesktopLink != "" {
		v.DesktopQR = qrSVG(v.DesktopLink)
	}
	if ws != nil {
		v.Persona, v.Orchestrator, v.Selectable, v.Updates = ws.Persona, ws.Orchestrator, sr.advancedPage, g.upgrader != nil
		v.Status, v.Ref, v.Detail = ws.Status, ws.Ref.atespace+"/"+ws.Ref.name, ws.Detail
		v.GitName, v.GitEmail, v.GitSaved = gitIdentity(ws, email)
		v.BobKeySaved, v.KiroKeySaved, v.OpenRouterKeySaved, v.GitHubLogin = ws.BobKeySaved, ws.KiroKeySaved, ws.OpenRouterKeySaved, githubLogin(ws)
		v.AnthropicKeySaved, v.OpenAIKeySaved = ws.AnthropicKeySaved, ws.OpenAIKeySaved
		v.SSHGitHubPull, v.SSHKeysCount, v.SSHKeysSyncAt, v.SSHKeysPending = ws.SSHGitHubPull, ws.SSHKeysCount, ws.SSHKeysSyncAt, ws.SSHKeysPending
		v.SSHManualFPs, v.SSHGitHubFPs = strings.Join(ws.SSHManualFPs, ", "), strings.Join(ws.SSHGitHubFPs, ", ")
		if v.SSHShown && ws.Status == statusReady {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if cfg, err := g.sshKeys.LoadSSHKeys(ctx, ws.User); err == nil {
				v.SSHManualKeysText = strings.Join(cfg.ManualKeys, "\n")
			}
			cancel()
		}
		v.Multiple = sr.extras && len(ws.Extras) > 0 // mayUseExtraWorkspaces, as readyExtra
		v.Refresh = ws.Status == statusCreating || ws.Status == statusUpdating
		if sr.advancedPage {
			v.AllPersonas = g.personas.names
		} else if ws.Status == statusReady {
			var extras []*workspace
			if v.Multiple {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				extras = g.extras(ctx, ws)
				cancel()
			}
			v.Workspaces = g.workspaceRows(ws, extras, sr.currentExtra)
			for _, x := range extras {
				v.Refresh = v.Refresh || x.Status == statusCreating || x.Status == statusUpdating
			}
		}
		if g.idle != nil {
			v.Idle, v.IdlePaused = true, ws.IdleSuspended
			v.IdleChoices = idleOptions(*g.idle, ws.IdleTimeout)
		}
	} else if v.SSHShown {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if pre, err := g.sshKeys.LoadPreSSHKeys(ctx, email); err == nil {
			v.SSHGitHubPull = pre.GitHubPull
			v.SSHManualKeysText = strings.Join(pre.ManualKeys, "\n")
			v.SSHManualFPs = strings.Join(pre.ManualFPs, ", ")
		}
		cancel()
	}
	if sr.advancedPage {
		v.PersonaRules, v.DefaultPersona = g.teams.rules(), g.personas.def
	}
	v.Bob, v.Kiro, v.OpenRouter, v.Anthropic, v.OpenAI = g.bob != nil, g.kiro != nil, g.openrouter != nil, g.anthropic != nil, g.openai != nil
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	t := onboardPage
	if sr.advancedPage {
		t = advancedPage
	}
	_ = t.Execute(w, v)
}

func (g *gateway) create(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	persona := g.teams.pick(r.Header.Values(g.groupsHeader), g.personas.def)
	if p := r.PostFormValue("persona"); p != "" && p != persona {
		switch {
		case !g.isAdmin(r):
			slog.Warn("persona refused", "email", email, "persona", p)
			g.renderSetup(w, r, email, "Only admins can choose a persona.")
			return
		case !g.personas.has(p):
			g.renderSetup(w, r, email, "Unknown persona.")
			return
		case !g.personas.allowsPrimary(p):
			g.renderSetup(w, r, email, "This persona is only available for extra workspaces.")
			return
		}
		persona = p
	}
	cfg, ok := g.creationConfig(r)
	if !ok {
		g.renderSetup(w, r, email, "Choose Quark, T3 Code or Paperclip.")
		return
	}
	ws, isNew, err := g.reg.Claim(ctx, email, persona, cfg)
	g.noteGroups(ws, r)
	switch {
	case errors.Is(err, errFull):
		slog.Info("workspace cap reached", "email", email)
		g.log(requestLog{Email: email, Action: "create", Result: "full"})
		g.render(w, email, nil, "This cluster is full: no more workspaces can be created right now.")
		return
	case err != nil:
		g.render(w, email, nil, errText(err, "Creating your workspace failed. Try again."))
		return
	}
	if !isNew {
		retry := false
		if ws.Status == statusFailed || ws.Status == statusCreating {
			retry, err = g.reg.Retry(ctx, ws.User, time.Now().Add(-staleCreate))
			if err != nil {
				g.render(w, email, ws, errText(err, "Retrying failed. Try again."))
				return
			}
		}
		if !retry { // ready, or another request is already provisioning it
			http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
			return
		}
	}
	slog.Info("provisioning", "email", email, "user", ws.User, "persona", ws.Persona, "retry", !isNew)
	go g.provision(email, ws) //nolint:gosec // async provisioning intentionally outlives the HTTP redirect
	http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
}

// provision runs detached from the request: the browser polls /quark8s/settings meanwhile.
func (g *gateway) provision(email string, ws *workspace) {
	ctx, cancel := context.WithTimeout(context.Background(), provisionTimeout)
	defer cancel()
	e := requestLog{User: ws.User, Email: email, Action: "create", Result: statusReady, Ref: ws.Ref}
	err := g.prov.Provision(ctx, ws.Ref, ws.Persona, ownerEgress(ws))
	if err != nil {
		slog.Error("provision", "user", ws.User, "err", err)
		e.Result, e.Detail = statusFailed, err.Error()
	}
	if err == nil { // so a new workspace can commit right away and accept SSH keys; best effort, the page can set them again
		name, mail, _ := gitIdentity(ws, email)
		if err := g.prov.GitIdentity(ctx, ws.Ref, name, mail); err != nil {
			slog.Warn("default git identity", "user", ws.User, "err", err)
		}
		g.applySSHKeysOnProvision(ctx, email, ws)
	}
	e.WorkerPod, e.Node = g.prov.Assignment(ctx, ws.Ref)
	if err == nil {
		g.pushHostLabel(ctx, ws, e.Node)
	}
	if err := g.reg.SetStatus(ctx, ws.User, e.Result, e.Detail); err != nil {
		slog.Error("set status", "user", ws.User, "err", err)
	}
	g.log(e)
	slog.Info("provisioned", "user", ws.User, "result", e.Result, "worker_pod", e.WorkerPod, "node", e.Node)
}

// pairBrowser is POST /quark8s/pair: it points this browser at the main workspace and opens it. quarkd has no pairing,
// so there is no token to fetch; SSO at the edge already authenticated the browser.
// openDestination returns where to send the browser when opening ws: "/" for Quark, or
// "/pair#token=<credential>" for a T3 workspace (issuing a one-time pairing token from :8081).
func (g *gateway) openDestination(ctx context.Context, ws *workspace) (string, error) {
	if ws.Orchestrator != "t3" {
		return "/", nil
	}
	token, err := g.prov.T3Pair(ctx, ws.Ref)
	if err != nil {
		return "", err
	}
	return "/pair#token=" + url.QueryEscape(token), nil
}

func t3PairErrorMessage(err error) string {
	if errors.Is(err, errT3PairUnsupported) {
		return "This workspace image does not support T3 Code pairing. Update the workspace image and try again."
	}
	return "Could not sign your browser into T3. Try again."
}

func (g *gateway) pairBrowser(w http.ResponseWriter, r *http.Request, email string) {
	ws, ok := g.readyForOpen(w, r, email)
	if !ok {
		return
	}
	dest, err := g.openDestination(r.Context(), ws)
	if err != nil {
		slog.Warn("t3 pair", "user", ws.User, "err", err)
		g.render(w, email, ws, t3PairErrorMessage(err))
		return
	}
	clearExtraCookie(w) // the main workspace is what "/" must reach
	g.logOpen(r.Context(), ws, email, "pair", "")
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, dest, http.StatusSeeOther) //nolint:gosec // dest is "/" or "/pair#token=..." from openDestination, never user input
}

// pairDesktop is POST /quark8s/pair-desktop (admins, APP_WORKSPACE_HOST set). Quark has no pairing tokens yet
// (quark-repo-todo.md Q12-Q14), so it only explains that.
func (g *gateway) pairDesktop(w http.ResponseWriter, r *http.Request, email string) {
	ws, err := g.reg.Lookup(r.Context(), email)
	g.render(w, email, ws, lookupMsg(err, "Desktop and phone app pairing is not available with Quark yet."))
}

// readyForOpen is email's workspace when it is ready and awake enough to open; otherwise it renders the reason (or
// sends the browser to the switch page, which wakes it) and reports false.
func (g *gateway) readyForOpen(w http.ResponseWriter, r *http.Request, email string) (*workspace, bool) {
	ws, err := g.reg.Lookup(r.Context(), email)
	if err != nil || ws == nil || ws.Status != statusReady {
		g.render(w, email, ws, lookupMsg(err, "Your workspace is not ready yet."))
		return nil, false
	}
	if g.wakeFirst(w, r, ws.Ref, "") { // the switch page wakes it
		return nil, false
	}
	return ws, true
}

// logOpen records that email opened ws (the registry request log) and refreshes the workspace's host label, since the
// actor may have moved node since the last push. The push is detached so older workspaces' 404 retries don't delay Open.
func (g *gateway) logOpen(ctx context.Context, ws *workspace, email, action, detail string) {
	e := requestLog{User: ws.User, Email: email, Action: action, Result: "ok", Ref: ws.Ref, Detail: detail}
	e.WorkerPod, e.Node = g.prov.Assignment(ctx, ws.Ref)
	g.log(e)
	go func() { //nolint:gosec // best-effort host-label push intentionally outlives the HTTP request
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		g.pushHostLabel(ctx, ws, e.Node)
	}()
}

// githubLogin is the connected GitHub login, "" when not connected or the /user probe failed.
func githubLogin(ws *workspace) string {
	if ws.GitHubLogin == "(unknown)" {
		return ""
	}
	return ws.GitHubLogin
}

// hostLabel is <GitHub login, else user id>@<short node name>, e.g. jane@ip-10-42-4-123; "" without a node.
func hostLabel(ws *workspace, node string) string {
	short, _, _ := strings.Cut(node, ".")
	if short == "" {
		return ""
	}
	who := githubLogin(ws)
	if who == "" {
		who = ws.User
	}
	return who + "@" + short
}

// pushHostLabel is best effort: the workspace keeps its previous label (or "dev@actor") on failure.
func (g *gateway) pushHostLabel(ctx context.Context, ws *workspace, node string) {
	label := hostLabel(ws, node)
	if label == "" {
		return
	}
	if err := g.prov.HostLabel(ctx, ws.Ref, label, githubLogin(ws)); err != nil {
		slog.Warn("host label", "user", ws.User, "err", err)
		return
	}
	g.mu.Lock()
	g.labels[ws.User] = label + " " + githubLogin(ws)
	g.mu.Unlock()
}

// refreshHostLabel pushes the host label when it differs from what this replica last pushed (always, after a gateway
// restart): provision and pairing alone miss workspaces upgraded or moved since, and GitHub connects. The label file
// lives in the workspace's home, so it survives image upgrades and one push per change is enough.
func (g *gateway) refreshHostLabel(ws *workspace) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, node := g.prov.Assignment(ctx, ws.Ref)
	label := hostLabel(ws, node)
	g.mu.Lock()
	same := g.labels[ws.User] == label+" "+githubLogin(ws)
	g.mu.Unlock()
	if label != "" && !same {
		g.pushHostLabel(ctx, ws, node)
	}
}

func (g *gateway) saveGitIdentity(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	ws, err := g.reg.Lookup(ctx, email)
	if err != nil || ws == nil || ws.Status != statusReady {
		g.render(w, email, ws, errText(err, "Your workspace is not ready yet."))
		return
	}
	name, mail := strings.TrimSpace(r.PostFormValue("name")), strings.TrimSpace(r.PostFormValue("email"))
	if !gitName.MatchString(name) || !gitEmail.MatchString(mail) {
		g.render(w, email, ws, "Enter a name and an email address (no < or >, not starting with -).")
		return
	}
	if err := g.reg.SetGitIdentity(ctx, ws.User, name, mail); err != nil {
		g.render(w, email, ws, errText(err, "Saving failed. Try again."))
		return
	}
	ws.GitName, ws.GitEmail = name, mail
	e := requestLog{User: ws.User, Email: email, Action: "git-identity", Result: "ok", Ref: ws.Ref}
	notice := "Saved. git in your workspace now commits as " + name + " <" + mail + ">."
	if err := g.prov.GitIdentity(ctx, ws.Ref, name, mail); err != nil {
		slog.Error("git identity", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		notice = "Saved, but your workspace could not be updated (older workspaces lack this). In its terminal, run " +
			"git config --global user.name and git config --global user.email."
	}
	for _, x := range g.extras(ctx, ws) { // running ones only: a push would resume a paused one
		if x.Status != statusReady || g.actorRunning == nil {
			continue
		}
		if running, err := g.actorRunning(ctx, x.Ref); err == nil && running {
			if err := g.prov.GitIdentity(ctx, x.Ref, name, mail); err != nil {
				slog.Warn("extra git identity", "user", ws.User, "name", x.Name, "err", err)
			}
		}
	}
	g.log(e)
	g.renderNotice(w, email, ws, "", notice)
}

func (g *gateway) log(e requestLog) {
	if e.User == "" {
		e.User = "-" // no workspace claimed (cap reached)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.reg.Log(ctx, e); err != nil {
		slog.Error("request log", "action", e.Action, "user", e.User, "err", err)
	}
}

// idleOptions is the settings select: the default first, then every allowed choice; the saved one is selected.
func idleOptions(c idleConfig, saved time.Duration) []idleOption {
	opts := []idleOption{{Value: "", Label: "Default (" + fmtIdle(c.timeout(0)) + ")", Selected: !c.allowed(saved)}}
	for _, d := range c.choices() {
		opts = append(opts, idleOption{Value: strconv.Itoa(int(d / time.Minute)), Label: fmtIdle(d), Selected: d == saved && c.allowed(saved)})
	}
	return opts
}

func (g *gateway) saveIdleTimeout(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	ws, err := g.reg.Lookup(ctx, email)
	if err != nil || ws == nil || ws.Status != statusReady {
		g.render(w, email, ws, errText(err, "Your workspace is not ready yet."))
		return
	}
	var d time.Duration
	if v := r.PostFormValue("timeout"); v != "" {
		m, err := strconv.Atoi(v)
		if d = time.Duration(m) * time.Minute; err != nil || !g.idle.allowed(d) {
			g.render(w, email, ws, "Pick one of the listed times.")
			return
		}
	}
	if err := g.reg.SetIdleTimeout(ctx, ws.User, d); err != nil {
		g.render(w, email, ws, errText(err, "Saving failed. Try again."))
		return
	}
	ws.IdleTimeout = d
	g.log(requestLog{User: ws.User, Email: email, Action: "idle-timeout", Result: "ok", Ref: ws.Ref, Detail: fmtIdle(g.idle.timeout(d))})
	g.renderNotice(w, email, ws, "", "Saved. Your workspace pauses after "+fmtIdle(g.idle.timeout(d))+" without agent activity.")
}
