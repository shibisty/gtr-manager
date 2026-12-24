package commands

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const devApp = `package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, %q) })
	if err := http.ListenAndServe(os.Getenv("HTTP_ADDR"), nil); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
`

// syncBuffer is an io.Writer for the output of a session that runs in
// another goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// devE2E runs gtr dev on a small HTTP program and checks the loop: serve,
// change, the first request after a save sees it, an error page for broken
// code, and the fix.
func devE2E(t *testing.T, mode, wantTier string) {
	project(t, `{"name":"app","version":"0.1.0","dev":{"wait":"60s"}}`)
	out := &syncBuffer{}
	Stdout, Stderr = out, out
	os.WriteFile("go.mod", []byte("module app\n\ngo 1.26\n"), 0o644)
	write := func(body string) {
		if err := os.WriteFile("main.go", []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(strings.Replace(devApp, "%q", `"v1"`, 1))
	addr, err := freeAddr()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTP_ADDR", addr)
	// GTR_DEV_TEST_HOME keeps the engine and hosts between runs (the first
	// install and host build take minutes, longer on Windows).
	gtrHome := os.Getenv("GTR_DEV_TEST_HOME")
	if gtrHome == "" {
		gtrHome = filepath.Join(t.TempDir(), "home")
	}
	t.Setenv("GTR_HOME", gtrHome)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runDev(ctx, []string{"--mode", mode}) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("gtr dev did not stop")
		}
	}()
	url := "http://" + addr + "/"
	fetch := func() (int, string, string) {
		resp, err := http.Get(url)
		if err != nil {
			return 0, err.Error(), ""
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header.Get("X-Gtr-Dev-Tier")
	}
	wait := 3 * time.Minute
	if mode != "native" {
		wait = 15 * time.Minute // a cold engine install and host build
	}
	deadline := time.Now().Add(wait)
	for {
		if code, body, _ := fetch(); code == 200 && body == "v1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("v1 never served; output:\n%s", out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mode == "tiered" { // wait for the interpreter
		for !strings.Contains(out.String(), "interpreter ready") {
			if time.Now().After(deadline) {
				t.Fatalf("no interpreter; output:\n%s", out.String())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	write(strings.Replace(devApp, "%q", `"version 2"`, 1))
	if code, body, tier := fetch(); code != 200 || body != "version 2" || tier != wantTier {
		t.Fatalf("first request after the save: %d %q tier %q; output:\n%s", code, body, tier, out.String())
	}
	write("package main\n\nfunc main() { undefinedThing() }\n")
	code, body, _ := fetch()
	if code != 500 || !strings.Contains(body, "undefinedThing") {
		t.Fatalf("broken code: %d %q; output:\n%s", code, body, out.String())
	}
	write(strings.Replace(devApp, "%q", `"v3"`, 1))
	if code, body, _ := fetch(); code != 200 || body != "v3" {
		t.Fatalf("after the fix: %d %q; output:\n%s", code, body, out.String())
	}
}

func TestDevNativeProxy(t *testing.T) {
	if testing.Short() {
		t.Skip("builds programs")
	}
	devE2E(t, "native", "native")
}

// TestDevTiered needs the engine: GTR_DEVHOST (file:/path/to/gtr-devhost or
// a registry source) and a GTR_GOPROXY that has its modules.
func TestDevTiered(t *testing.T) {
	if os.Getenv("GTR_DEVHOST") == "" {
		t.Skip("set GTR_DEVHOST to run the interpreted tier")
	}
	wd, _ := os.Getwd()
	bin := filepath.Join(t.TempDir(), "gtr-manager")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/gtr-manager")
	cmd.Dir = filepath.Join(wd, "..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building gtr-manager: %v\n%s", err, out)
	}
	old := selfExecutable
	selfExecutable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { selfExecutable = old })
	devE2E(t, "tiered", "interp")
}
