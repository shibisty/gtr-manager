package commands

import (
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// devProxy holds the program's address for gtr dev (ADR-0013 §2): requests
// go to the instance that serves now, wait while a newer one starts, and
// get an error page when the newest code cannot run.
type devProxy struct {
	wait  time.Duration
	check func(arrived time.Time, asset bool) // looks for changed files before a request is served

	mu      sync.Mutex
	changed chan struct{} // closed and replaced on every state change
	current *devInstance  // ready and serving
	pending bool          // a newer generation is starting: new requests wait for it
	page    *devPage      // the newest code failed: show this
	gen     int
}

type devPage struct {
	Gen    int           `json:"gen"`
	Tier   string        `json:"tier"`  // "interp", "native", "program"
	Title  string        `json:"title"` // one line
	Items  []devPageItem `json:"diagnostics,omitempty"`
	Output string        `json:"output,omitempty"`
}

type devPageItem struct {
	File string `json:"file,omitempty"`
	Line int    `json:"line,omitempty"`
	Col  int    `json:"col,omitempty"`
	Msg  string `json:"msg"`
}

func newDevProxy(wait time.Duration) *devProxy {
	return &devProxy{wait: wait, changed: make(chan struct{})}
}

func (p *devProxy) notify() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// markPending makes new requests wait: a change was found and its
// generation is about to start.
func (p *devProxy) markPending() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending = true
	p.notify()
}

// starting marks a new generation: requests wait for its first instance.
func (p *devProxy) starting(gen int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gen, p.pending, p.page = gen, true, nil
	p.notify()
}

// serve makes inst the instance that answers; the previous one is returned
// for the caller to stop.
func (p *devProxy) serve(inst *devInstance) (previous *devInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	previous, p.current = p.current, inst
	if inst.gen >= p.gen {
		p.pending, p.page = false, nil
	}
	p.notify()
	return previous
}

// fail shows page for its generation; the serving instance is returned for
// the caller to stop (the newest code is broken, as in PHP).
func (p *devProxy) fail(page *devPage) (previous *devInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if page.Gen < p.gen {
		return nil
	}
	previous, p.current = p.current, nil
	p.pending, p.page = false, page
	p.notify()
	return previous
}

// gone forgets inst if it was serving (it exited).
func (p *devProxy) gone(inst *devInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == inst {
		p.current = nil
		p.notify()
	}
}

func (p *devProxy) state() (cur *devInstance, pending bool, page *devPage, gen int, changed chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current, p.pending, p.page, p.gen, p.changed
}

const devStatePath = "/__gtr/dev/state"

func (p *devProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == devStatePath {
		cur, pending, page, gen, _ := p.state()
		st := map[string]any{"gen": gen, "pending": pending, "ok": page == nil && cur != nil && !pending}
		if cur != nil {
			st["tier"], st["instanceGen"] = cur.tier, cur.gen
		}
		if page != nil {
			st["error"] = page
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(st)
		return
	}
	if p.check != nil {
		p.check(time.Now(), isAsset(r))
	}
	deadline := time.NewTimer(p.wait)
	defer deadline.Stop()
	for {
		cur, pending, page, gen, changed := p.state()
		switch {
		case !pending && page != nil:
			writeDevPage(w, r, page, http.StatusInternalServerError)
			return
		case !pending && cur != nil:
			cur.proxy.ServeHTTP(w, r)
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		case <-deadline.C:
			writeDevPage(w, r, &devPage{Gen: gen, Tier: "program", Title: fmt.Sprintf("The program is not serving yet (waited %s)", p.wait),
				Output: "gtr dev is still building or starting it; see the console."}, http.StatusServiceUnavailable)
			return
		}
	}
}

// isAsset: a browser loading a page's style, script, image, font or media
// (Sec-Fetch-Dest). Such requests come in bursts right after the page and
// may reuse a fresh snapshot; a navigation, a fetch() / API call and a
// client that sends no Sec-Fetch-Dest (curl, tests) are always checked, so
// the first of them after a save gets the new version.
func isAsset(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "style", "script", "image", "font", "audio", "video", "track", "manifest", "object", "embed", "paintworklet", "audioworklet", "sharedworker", "worker", "xslt":
		return true
	}
	return false
}

// newInstanceProxy forwards to an instance and marks its responses with the
// tier that served them.
func newInstanceProxy(inst *devInstance) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: inst.addr}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set("X-Gtr-Dev-Tier", inst.tier)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeDevPage(w, r, &devPage{Gen: inst.gen, Tier: inst.tier, Title: "The program did not answer: " + err.Error(), Output: inst.out.String()}, http.StatusBadGateway)
		},
		FlushInterval: -1, // server-sent events, streaming
	}
}

func writeDevPage(w http.ResponseWriter, r *http.Request, page *devPage, status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Gtr-Dev-Tier", page.Tier)
	if strings.Contains(r.Header.Get("Accept"), "application/json") && !strings.Contains(r.Header.Get("Accept"), "text/html") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": page})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprint(w, renderDevPage(page))
}

func renderDevPage(page *devPage) string {
	var b strings.Builder
	tier := map[string]string{"interp": "interpreter", "native": "go build", "program": "program"}[page.Tier]
	if tier == "" {
		tier = page.Tier
	}
	fmt.Fprintf(&b, `<!doctype html><html><head><meta charset="utf-8"><title>gtr dev: %s</title><style>
body{font:14px/1.45 system-ui,sans-serif;margin:0;background:#1e1e24;color:#e6e6e6}
header{background:#b3261e;color:#fff;padding:14px 22px}header h1{font-size:17px;margin:0}header p{margin:4px 0 0;opacity:.85}
main{padding:18px 22px}ol{padding-left:20px}li{margin:0 0 12px}a{color:#8ab4f8}
pre{white-space:pre-wrap;background:#121216;border-radius:6px;padding:12px;overflow:auto;font:12.5px/1.45 ui-monospace,Consolas,monospace}
.msg{white-space:pre-wrap;font-family:ui-monospace,Consolas,monospace}small{opacity:.7}
</style></head><body><header><h1>%s</h1><p>gtr dev · %s · this page reloads when the next version is ready</p></header><main>`,
		html.EscapeString(page.Title), html.EscapeString(page.Title), html.EscapeString(tier))
	if len(page.Items) > 0 {
		b.WriteString("<ol>")
		for _, it := range page.Items {
			b.WriteString("<li>")
			if it.File != "" {
				pos := it.File + ":" + strconv.Itoa(it.Line)
				if it.Col > 0 {
					pos += ":" + strconv.Itoa(it.Col)
				}
				link := "vscode://file/" + strings.TrimPrefix(filepath.ToSlash(pos), "/")
				fmt.Fprintf(&b, `<a href="%s">%s</a><br>`, html.EscapeString(link), html.EscapeString(pos))
			}
			fmt.Fprintf(&b, `<span class="msg">%s</span></li>`, html.EscapeString(it.Msg))
		}
		b.WriteString("</ol>")
	}
	if page.Output != "" {
		fmt.Fprintf(&b, "<small>output</small><pre>%s</pre>", html.EscapeString(page.Output))
	}
	fmt.Fprintf(&b, `</main><script>
(function(){var gen=%d;function poll(){fetch(%q,{cache:"no-store"}).then(function(r){return r.json()}).then(function(s){
if(s.ok||(s.gen>gen&&!s.pending)){location.reload();return}setTimeout(poll,700)}).catch(function(){setTimeout(poll,1500)})}setTimeout(poll,700)})();
</script></body></html>`, page.Gen, devStatePath)
	return b.String()
}

// freeAddr returns a loopback address with a port nobody listens on now.
func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer l.Close()
	return l.Addr().String(), nil
}
