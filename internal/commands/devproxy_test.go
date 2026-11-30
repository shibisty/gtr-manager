package commands

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// backend is an instance whose proxy is a test server.
func backend(t *testing.T, tier string, gen int, body string) *devInstance {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body+" "+r.Host)
	}))
	t.Cleanup(srv.Close)
	inst := &devInstance{tier: tier, gen: gen, addr: strings.TrimPrefix(srv.URL, "http://"), out: &tailBuffer{}}
	inst.proxy = newInstanceProxy(inst)
	return inst
}

func get(t *testing.T, h http.Handler, accept string) (int, string, http.Header) {
	t.Helper()
	req := httptest.NewRequest("GET", "http://app.test/x", nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String(), rec.Header()
}

func TestDevProxyServesAndSwaps(t *testing.T) {
	p := newDevProxy(2 * time.Second)
	p.starting(1)
	interp := backend(t, "interp", 1, "v1-interp")
	if prev := p.serve(interp); prev != nil {
		t.Fatalf("previous %v", prev)
	}
	code, body, h := get(t, p, "")
	if code != 200 || body != "v1-interp app.test" || h.Get("X-Gtr-Dev-Tier") != "interp" {
		t.Fatalf("%d %q %v", code, body, h)
	}
	native := backend(t, "native", 1, "v1-native")
	if prev := p.serve(native); prev != interp {
		t.Fatalf("previous %v", prev)
	}
	if _, body, h := get(t, p, ""); body != "v1-native app.test" || h.Get("X-Gtr-Dev-Tier") != "native" {
		t.Fatalf("%q %v", body, h)
	}
}

// A request during a change waits for the new instance instead of getting
// the old version or an error.
func TestDevProxyWaitsForNewGeneration(t *testing.T) {
	p := newDevProxy(5 * time.Second)
	p.starting(1)
	p.serve(backend(t, "native", 1, "old"))
	p.starting(2)
	done := make(chan string, 1)
	go func() {
		_, body, _ := get(t, p, "")
		done <- body
	}()
	select {
	case b := <-done:
		t.Fatalf("answered before the new version: %q", b)
	case <-time.After(100 * time.Millisecond):
	}
	p.serve(backend(t, "interp", 2, "new"))
	select {
	case b := <-done:
		if b != "new app.test" {
			t.Fatalf("got %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting")
	}
}

func TestDevProxyErrorPage(t *testing.T) {
	p := newDevProxy(time.Second)
	p.starting(3)
	old := backend(t, "native", 2, "old")
	p.current = old
	page := &devPage{Gen: 3, Tier: "native", Title: "go build failed",
		Items: []devPageItem{{File: "/p/main.go", Line: 12, Col: 3, Msg: "undefined: x <b>"}}, Output: "./main.go:12:3: undefined: x"}
	if prev := p.fail(page); prev != old {
		t.Fatalf("previous %v", prev)
	}
	code, body, h := get(t, p, "text/html")
	if code != 500 || !strings.Contains(body, "go build failed") || !strings.Contains(body, "vscode://file//p/main.go:12:3") ||
		!strings.Contains(body, "undefined: x &lt;b&gt;") || h.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("%d %v\n%s", code, h, body)
	}
	code, body, _ = get(t, p, "application/json")
	var j struct{ Error devPage }
	if code != 500 || json.Unmarshal([]byte(body), &j) != nil || j.Error.Items[0].Line != 12 {
		t.Fatalf("%d %s", code, body)
	}
	// An older generation cannot replace the page of a newer one.
	if p.fail(&devPage{Gen: 2, Title: "stale"}) != nil {
		t.Fatal("stale page accepted")
	}
	// The state endpoint drives the page's reload.
	req := httptest.NewRequest("GET", devStatePath, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	var st struct {
		Gen int
		OK  bool
	}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Gen != 3 || st.OK {
		t.Fatalf("state %s", rec.Body.String())
	}
	// The fixed version clears the page.
	p.starting(4)
	p.serve(backend(t, "interp", 4, "fixed"))
	if code, body, _ := get(t, p, ""); code != 200 || !strings.HasPrefix(body, "fixed") {
		t.Fatalf("%d %q", code, body)
	}
}

func TestDevProxyTimeout(t *testing.T) {
	p := newDevProxy(50 * time.Millisecond)
	p.starting(1)
	code, body, _ := get(t, p, "application/json")
	if code != 503 || !strings.Contains(body, "not serving yet") {
		t.Fatalf("%d %s", code, body)
	}
}

func TestDevProxyChecksBeforeServing(t *testing.T) {
	p := newDevProxy(time.Second)
	p.starting(1)
	p.serve(backend(t, "native", 1, "old"))
	checked := 0
	p.check = func(time.Time) {
		checked++
		p.markPending()
		go func() {
			time.Sleep(20 * time.Millisecond)
			p.starting(2)
			p.serve(backend(t, "interp", 2, "saved"))
		}()
	}
	if _, body, _ := get(t, p, ""); checked != 1 || !strings.HasPrefix(body, "saved") {
		t.Fatalf("checked %d, %q", checked, body)
	}
}

func TestParseGoErrors(t *testing.T) {
	abs := "/p/b.go"
	if runtime.GOOS == "windows" {
		abs = `C:\p\b.go`
	}
	out := "# app\n./main.go:12:3: undefined: x\n\thave ()\n" + abs + ":7: missing return\nweb/r.go:3:1: syntax error: unexpected }\nnot a position\n"
	items := parseGoErrors(out, filepath.FromSlash("/proj"))
	if len(items) != 3 {
		t.Fatalf("%+v", items)
	}
	if items[0].File != filepath.FromSlash("/proj/main.go") || items[0].Line != 12 || items[0].Col != 3 || items[0].Msg != "undefined: x\n\thave ()" {
		t.Errorf("%+v", items[0])
	}
	if items[1].File != abs || items[1].Line != 7 || items[1].Col != 0 || items[1].Msg != "missing return" {
		t.Errorf("%+v", items[1])
	}
	if items[2].Msg != "syntax error: unexpected }" {
		t.Errorf("%+v", items[2])
	}
	// A drive letter is not a line number.
	if f, pos, ok := cutGoPos(`C:\p\b.go:7:2: x`); !ok || f != `C:\p\b.go` || pos.line != 7 || pos.col != 2 || pos.msg != "x" {
		t.Errorf("%q %+v %v", f, pos, ok)
	}
}

func TestLoadDevConfig(t *testing.T) {
	project(t, `{"name":"app","version":"1.0.0","dev":{"mode":"interp","wait":"10s","compile":["passport/..."]}}`)
	c, err := loadDevConfig(load(t))
	if err != nil || c.Mode != "interp" || c.Wait != "10s" || c.Compile[0] != "passport/..." {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{`{"mode":"jit"}`, `{"swap":"later"}`, `{"wait":"soon"}`} {
		project(t, `{"name":"app","version":"1.0.0","dev":`+bad+`}`)
		if _, err := loadDevConfig(load(t)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestTailBuffer(t *testing.T) {
	var b tailBuffer
	b.Write([]byte(strings.Repeat("a", tailMax)))
	b.Write([]byte("end"))
	if s := b.String(); len(s) != tailMax || !strings.HasSuffix(s, "end") {
		t.Fatalf("len %d", len(s))
	}
}
