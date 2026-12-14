package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"sync"
	"time"

	"ground-control/internal/haul"
)

// HaulStatus is the status page of a move (gc haul-status). It runs while the old hub is stopped and reads one file, the one the
// final script writes. It has no sign-in, no state and no way to change anything: the port is on the loopback of the old host only.
type HaulStatus struct {
	File string
	Now  func() time.Time

	mu        sync.Mutex
	finalSeen time.Time
}

// NewHaulStatus is the page of the status file at path.
func NewHaulStatus(path string) *HaulStatus { return &HaulStatus{File: path, Now: time.Now} }

var statusMarks = map[string]template.HTML{
	"done":  `<svg class="ic" viewBox="0 0 16 16"><path d="M3 8.5l3.5 3.5L13 4.5"/></svg>`,
	"fail":  `<svg class="ic" viewBox="0 0 16 16"><path d="M4 4l8 8M12 4l-8 8"/></svg>`,
	"run":   `<span class="ring"></span>`,
	"stale": "●",
	"todo":  "○",
}

type statusRow struct {
	Name, Class, Time string
	Mark              template.HTML
	Current           bool
}

type statusCard struct {
	Title, Addr, Updated, Reason, OldBack, Last, Tunnel, Open string
	State                                                     string
	Old                                                       bool
	Rows                                                      []statusRow
	Age                                                       int
	Linger                                                    int
}

func (h *HaulStatus) card() statusCard {
	now := h.Now()
	v := haul.ReadStatus(h.File, now)
	if v.HasFinal && !(v.State == "failure" && v.OldBack != "yes") { // the page stays while the old system is down or starting: the reason is here
		h.mu.Lock()
		if h.finalSeen.IsZero() {
			h.finalSeen = now
		}
		h.mu.Unlock()
	}
	c := statusCard{State: v.State, Addr: v.Addr, Reason: v.Reason, OldBack: v.OldBack, Last: v.Last, Tunnel: v.Tunnel, Open: v.Open, Age: v.AgeSecs,
		Linger: int(haul.StatusLinger / time.Second), Old: v.State == "stalled"}
	if c.Addr == "" {
		c.Addr = "the new host"
	}
	c.Title = "Moving to"
	if v.State == "success" {
		c.Title = "Moved to"
	}
	if v.State == "waiting" {
		c.Updated = "waiting for the helper"
	} else {
		c.Updated = fmt.Sprintf("updated %d s ago", max(v.AgeSecs, 0))
	}
	for _, s := range v.Steps {
		c.Rows = append(c.Rows, statusRow{Name: s.Name, Class: s.State, Time: s.Time, Mark: statusMarks[s.State], Current: s.State == "run"})
	}
	return c
}

// Expired is true when the final state has been shown for the whole linger time.
func (h *HaulStatus) Expired() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.finalSeen.IsZero() && h.Now().Sub(h.finalSeen) >= haul.StatusLinger
}

// Handler serves the page, the card that the page reloads every 2 seconds, and the bundled fonts.
func (h *HaulStatus) Handler() http.Handler {
	mux := http.NewServeMux()
	// Every other path is the page too: a dashboard tab that was open when the hub stopped reloads its own address and finds the page.
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		h.send(w, "haulstatus", h.card())
	})
	mux.HandleFunc("GET /card", func(w http.ResponseWriter, r *http.Request) {
		h.send(w, "statuscard", h.card())
	})
	mux.HandleFunc("GET /fonts/{name}", serveFont)
	return mux
}

func (h *HaulStatus) send(w http.ResponseWriter, name string, c statusCard) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; font-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	if err := statusTemplates.ExecuteTemplate(w, name, c); err != nil {
		http.Error(w, "page error", http.StatusInternalServerError)
	}
}

// Serve listens on addr until the context ends, or until the final state has been shown for a minute. Then it returns and the
// container, started with --rm, removes itself.
func (h *HaulStatus) Serve(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: h.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
		case err := <-errc:
			return err
		case <-tick.C:
			h.card() // sees the final state, even when nobody has the page open
			if !h.Expired() {
				continue
			}
		}
		down, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(down); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

var statusTemplates = template.Must(template.New("").Parse(`
{{define "statuscard"}}<section class="card" aria-live="polite" data-back="{{.OldBack}}">
  <div class="head"><h1>{{.Title}} <span class="addr">{{.Addr}}</span></h1><span class="upd{{if .Old}} old{{end}}">{{.Updated}}</span></div>
  {{if eq .State "success"}}<div class="verdict ok" role="status"><b><svg class="ic" viewBox="0 0 16 16"><path d="M3 8.5l3.5 3.5L13 4.5"/></svg> Done</b><p>The new system runs.</p></div>
  {{else if eq .State "failure"}}<div class="verdict bad" role="alert"><b><svg class="ic" viewBox="0 0 16 16"><path d="M4 4l8 8M12 4l-8 8"/></svg> Failed</b><p>Reason: {{.Reason}}</p></div>
  <ul class="facts">{{if eq .OldBack "starting"}}<li><span class="ring"></span> <b>Starting the old system again. This page reloads when the dashboard answers.</b></li>{{else}}<li><b>Old system is back: {{.OldBack}}.</b></li>{{end}}</ul>
  {{else if eq .State "stalled"}}<div class="verdict warn" role="alert"><b>! The helper stopped responding</b><p>No sign of life for {{.Age}} s. The last known state is shown below.</p></div>{{end}}
  <ol class="steps">{{range .Rows}}
    <li class="s-{{.Class}}"{{if .Current}} aria-current="step"{{end}}><span class="mark" aria-hidden="true">{{.Mark}}</span><span class="name">{{.Name}}</span><span class="t">{{.Time}}</span></li>{{end}}
  </ol>
  {{if eq .State "success"}}{{if .Tunnel}}<div class="label">Open the dashboard with an SSH tunnel</div>
  <div class="cmd">{{.Tunnel}}</div>
  <p class="hint">Then open <b>{{.Open}}</b> in a browser.</p>
  {{else if .Open}}<div class="label">Open the dashboard</div>
  <div class="cmd">{{.Open}}</div>{{end}}
  <p class="hint">This page closes itself in {{.Linger}} s.</p>{{end}}
  {{if .Last}}<div class="last"><div class="label">Last line</div><code>{{.Last}}</code></div>{{end}}
  {{if and (eq .State "failure") (eq .OldBack "yes")}}<p class="dnr calm">This page closes itself in {{.Linger}} s.</p>
  {{else if ne .State "success"}}<p class="dnr">Do not restart anything.</p>{{end}}
</section>{{end}}

{{define "haulstatus"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Moving to a new host</title>
<style>
:root { color-scheme: light dark;
  --bg:#d3dbe1; --raise:#fff; --well:#eef2f5; --ink:#091218; --mid:#26333e; --soft:#3d4b57; --faint:#4b5a66;
  --line:#cdd6dc; --edge:#b9c4cc; --you:#00656d; --working:#0f6a37; --waiting:#8f4a00; --waitwash:rgba(200,110,0,.10);
  --stuck:#b9162b; --stuckwash:rgba(185,22,43,.08); --workwash:rgba(15,106,55,.09);
  --font-display:"Chakra Petch", ui-sans-serif, "Segoe UI", sans-serif;
  --font-body:Inter, system-ui, sans-serif; --font-mono:"JetBrains Mono", ui-monospace, Menlo, monospace;
  --bgimg:linear-gradient(rgba(40,70,90,.05) 1px, transparent 1px) 0 0/48px 48px, linear-gradient(90deg, rgba(40,70,90,.05) 1px, transparent 1px) 0 0/48px 48px, #d3dbe1;
}
@media (prefers-color-scheme: dark) { :root {
  --bg:#04070a; --raise:#16212b; --well:#0a1016; --ink:#eef6fa; --mid:#c3d0da; --soft:#a4b3bf; --faint:#7d8c99;
  --line:#1d2a35; --edge:#212e3a; --you:#33e1da; --working:#4fe39a; --waiting:#ffa43a; --waitwash:rgba(255,164,58,.10);
  --stuck:#ff5468; --stuckwash:rgba(255,84,104,.09); --workwash:rgba(79,227,154,.09);
  --bgimg:radial-gradient(48rem 24rem at 0% -5%, rgba(51,225,218,.04), transparent 70%), linear-gradient(rgba(120,160,190,.03) 1px, transparent 1px) 0 0/48px 48px, linear-gradient(90deg, rgba(120,160,190,.03) 1px, transparent 1px) 0 0/48px 48px, #04070a; } }
@font-face { font-family:"Chakra Petch"; font-weight:600; src:url(/fonts/chakra-petch-600.woff2) format("woff2"); }
@font-face { font-family:"Chakra Petch"; font-weight:700; src:url(/fonts/chakra-petch-700.woff2) format("woff2"); }
@font-face { font-family:Inter; font-weight:400; src:url(/fonts/inter-400.woff2) format("woff2"); }
@font-face { font-family:Inter; font-weight:500; src:url(/fonts/inter-500.woff2) format("woff2"); }
@font-face { font-family:Inter; font-weight:600; src:url(/fonts/inter-600.woff2) format("woff2"); }
@font-face { font-family:"JetBrains Mono"; font-weight:400; src:url(/fonts/jetbrains-mono-400.woff2) format("woff2"); }
@font-face { font-family:"JetBrains Mono"; font-weight:500; src:url(/fonts/jetbrains-mono-500.woff2) format("woff2"); }
* { box-sizing:border-box; }
.ic { width:1em; height:1em; fill:none; stroke:currentColor; stroke-width:2.4; stroke-linecap:round; stroke-linejoin:round; vertical-align:-.125em; margin-right:.25em; }
.mark .ic { margin:0; width:1.1em; height:1.1em; }
html { background:var(--bg); -webkit-text-size-adjust:100%; }
body { margin:0; font:400 1rem/1.5 var(--font-body); color:var(--ink); background:var(--bgimg); min-height:100vh; }
main { max-width:40rem; margin:0 auto; padding:.75rem clamp(.5rem,3vw,1.5rem) 1.5rem; }
.card { background:var(--raise); border:1px solid var(--edge); border-radius:.25rem; padding:1.25rem; margin-bottom:.75rem; }
.head { display:flex; flex-wrap:wrap; justify-content:space-between; align-items:baseline; gap:.25rem 1rem; margin-bottom:1rem; }
h1 { margin:0; font:700 1.25rem/1.25 var(--font-display); letter-spacing:.06em; overflow-wrap:anywhere; }
h1 .addr { color:var(--you); }
.upd { font:400 .875rem/1.4 var(--font-mono); color:var(--soft); white-space:nowrap; }
.upd.old { color:var(--waiting); font-weight:500; }
.verdict { display:flex; flex-wrap:wrap; align-items:center; gap:.5rem; margin:0 0 1rem; padding:.75rem; border:1px solid currentColor; border-radius:.25rem; }
.verdict b { font:700 1.25rem/1.2 var(--font-display); letter-spacing:.1em; text-transform:uppercase; }
.verdict p { margin:0; flex-basis:100%; color:var(--ink); font-size:1rem; overflow-wrap:anywhere; }
.verdict.ok { color:var(--working); background:var(--workwash); } .verdict.bad { color:var(--stuck); background:var(--stuckwash); } .verdict.warn { color:var(--waiting); background:var(--waitwash); }
.steps { list-style:none; margin:0 0 1rem; padding:0; }
.steps li { display:grid; grid-template-columns:1.75rem 1fr auto; gap:.5rem; align-items:baseline; padding:.5rem 0; border-top:1px solid var(--line); min-height:2.75rem; }
.steps li:first-child { border-top:0; }
.mark { font:600 1rem/1.5 var(--font-mono); text-align:center; }
.t { font:500 .875rem/1.5 var(--font-mono); color:var(--soft); text-align:right; white-space:nowrap; }
.name { overflow-wrap:anywhere; }
.s-done .mark { color:var(--working); } .s-done .name { color:var(--soft); }
.s-run .mark { color:var(--you); }
.ring { display:inline-block; width:1.1em; height:1.1em; vertical-align:-.2em; border:.15em solid var(--edge); border-top-color:var(--you); border-radius:50%; animation:spin .9s linear infinite; }
@keyframes spin { to { transform:rotate(1turn); } } .s-run .name { font-weight:600; } .s-run .t { color:var(--ink); }
.s-todo .mark, .s-todo .name { color:var(--faint); }
.s-fail .mark, .s-fail .name { color:var(--stuck); font-weight:600; } .s-fail .t { color:var(--stuck); }
.s-stale .mark, .s-stale .name { color:var(--waiting); font-weight:600; } .s-stale .t { color:var(--waiting); }
.last { background:var(--well); border:1px solid var(--line); border-radius:.25rem; padding:.625rem .75rem; margin-bottom:1rem; }
.label { font:600 .875rem/1.2 var(--font-display); letter-spacing:.12em; text-transform:uppercase; color:var(--soft); margin-bottom:.25rem; }
.last code { display:block; font:400 .875rem/1.5 var(--font-mono); overflow-wrap:anywhere; color:var(--ink); }
.facts { margin:0 0 1rem; padding:0; list-style:none; }
.facts li { display:flex; gap:.5rem; align-items:flex-start; }
.facts .ring { flex:none; margin-top:.25rem; }
.cmd { background:var(--well); border:1px solid var(--line); border-radius:.25rem; padding:.625rem .75rem; margin:.25rem 0 .75rem; font:400 .875rem/1.5 var(--font-mono); overflow-wrap:anywhere; user-select:all; }
.hint { margin:0 0 1rem; color:var(--soft); }
.dnr { margin:0; font:600 1rem/1.4 var(--font-body); }
.dnr.calm { color:var(--soft); font-weight:500; }
</style></head>
<body>
<main id="card">{{template "statuscard" .}}</main>
<script>
var bad=0;
function back(){fetch('/',{cache:'no-store'}).then(function(){location.reload()}).catch(function(){setTimeout(back,2000)})}
function lost(){if(document.querySelector('[data-back=starting]')&&++bad>=3){bad=-1e9;back()}}
setInterval(function(){fetch('/card',{cache:'no-store'}).then(function(r){return r.ok?r.text():null}).then(function(t){if(t){bad=0;document.getElementById('card').innerHTML=t}else lost()}).catch(lost)},2000);
</script>
</body></html>{{end}}
`))
