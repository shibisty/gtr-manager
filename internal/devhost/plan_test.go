package devhost

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func pkg(ip, mod string, imports ...string) Package {
	p := Package{ImportPath: ip, Imports: imports}
	if mod != "" {
		p.Module = &Module{Path: mod}
	}
	return p
}

func TestNewPlan(t *testing.T) {
	pkgs := []Package{
		{ImportPath: "fmt", Standard: true},
		{ImportPath: "net/http", Standard: true, Imports: []string{"fmt"}},
		pkg("golang.org/x/sys/unix", "golang.org/x/sys"),
		pkg("github.com/klauspost/compress/zstd", "github.com/klauspost/compress", "golang.org/x/sys/unix", "fmt"),
		pkg("passport", "passport", "net/http"),
		pkg("passport/jwt", "passport", "passport"),
		pkg("fullstack/web", "fullstack", "net/http", "passport"),
		pkg("fullstack", "fullstack", "fullstack/web", "fullstack/asm"),
		pkg("fullstack/asm", "fullstack"),
		pkg("app", "app", "fullstack", "fullstack/web", "passport/jwt", "github.com/klauspost/compress/zstd", "fmt"),
	}
	pkgs[8].SFiles = []string{"add_amd64.s"} // own, but assembly: compiled
	own := map[string]bool{"fullstack": true, "app": true, "passport": true}
	everything := func(Package) bool { return true }
	plan := NewPlan(pkgs, "app", func(m Module) bool { return own[m.Path] }, everything, Rules{Compile: []string{"passport/..."}})

	if got := strings.Join(plan.Interpreted, " "); got != "app fullstack fullstack/web" {
		t.Errorf("interpreted: %s", got)
	}
	if got := strings.Join(plan.Compiled, " "); got != "fullstack/asm github.com/klauspost/compress/zstd golang.org/x/sys/unix passport passport/jwt" {
		t.Errorf("compiled: %s", got)
	}
	// x/sys is compiled, but only zstd's import: not a boundary package.
	if got := strings.Join(plan.Boundary, " "); got != "fullstack/asm github.com/klauspost/compress/zstd passport passport/jwt" {
		t.Errorf("boundary: %s", got)
	}
	if plan.Reason != "" {
		t.Errorf("reason: %s", plan.Reason)
	}
}

func TestNewPlanMainCannotBeInterpreted(t *testing.T) {
	pkgs := []Package{pkg("C", ""), pkg("app", "app", "C")}
	pkgs[1].CgoFiles = []string{"main.go"}
	all := func(Package) bool { return true }
	plan := NewPlan(pkgs, "app", func(Module) bool { return true }, all, Rules{})
	if plan.Reason != "the main package uses cgo" {
		t.Fatalf("reason %q", plan.Reason)
	}
	plan = NewPlan([]Package{pkg("tool", "tool")}, "tool", func(Module) bool { return false }, all, Rules{})
	if !strings.Contains(plan.Reason, "not part of the code being worked on") {
		t.Fatalf("reason %q", plan.Reason)
	}
	// dev.interpret brings a registry package into the interpreter.
	plan = NewPlan([]Package{pkg("tool", "tool")}, "tool", func(Module) bool { return false }, all, Rules{Interpret: []string{"tool"}})
	if plan.Reason != "" || len(plan.Interpreted) != 1 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestNewPlanInternalBoundary(t *testing.T) {
	pkgs := []Package{pkg("app/internal/simd", "app"), pkg("app", "app", "app/internal/simd")}
	pkgs[0].SFiles = []string{"x.s"}
	plan := NewPlan(pkgs, "app", func(Module) bool { return true }, func(Package) bool { return true }, Rules{})
	if !strings.Contains(plan.Reason, "app/internal/simd is an internal package") {
		t.Fatalf("reason %q", plan.Reason)
	}
}

// Only hot packages and their importers are interpreted; cold code of the
// project is compiled, internal packages follow their importers.
func TestNewPlanHot(t *testing.T) {
	pkgs := []Package{
		{ImportPath: "net/http", Standard: true},
		pkg("passport/passwordhash", "passport"),
		pkg("passport", "passport", "passport/passwordhash"),
		pkg("fullstack/internal/route", "fullstack"),
		pkg("fullstack/web", "fullstack", "net/http", "fullstack/internal/route"),
		pkg("fullstack/view", "fullstack"),
		pkg("fullstack", "fullstack", "fullstack/web", "fullstack/view", "passport"),
		pkg("app/notes", "app"),
		pkg("app", "app", "fullstack", "app/notes", "passport"),
	}
	own := func(Module) bool { return true }
	hotSet := map[string]bool{"app": true, "app/notes": true}
	hot := func(p Package) bool { return hotSet[p.ImportPath] }
	plan := NewPlan(pkgs, "app", own, hot, Rules{})
	if got := strings.Join(plan.Interpreted, " "); got != "app app/notes" {
		t.Errorf("interpreted: %s", got)
	}
	if got := strings.Join(plan.Boundary, " "); got != "fullstack passport" {
		t.Errorf("boundary: %s", got)
	}
	// Editing fullstack/web: it and its importers run from source, and so
	// does the internal package it imports; view and passport stay compiled.
	hotSet["fullstack/web"] = true
	plan = NewPlan(pkgs, "app", own, hot, Rules{})
	if got := strings.Join(plan.Interpreted, " "); got != "app app/notes fullstack fullstack/internal/route fullstack/web" {
		t.Errorf("interpreted: %s", got)
	}
	if got := strings.Join(plan.Boundary, " "); got != "fullstack/view passport" {
		t.Errorf("boundary: %s", got)
	}
	if plan.Reason != "" {
		t.Errorf("reason %q", plan.Reason)
	}
	// A generic package of the project runs from source with its importers.
	delete(hotSet, "fullstack/web")
	pkgs[5].Generic = true // fullstack/view
	plan = NewPlan(pkgs, "app", own, hot, Rules{})
	if got := strings.Join(plan.Interpreted, " "); got != "app app/notes fullstack fullstack/view" {
		t.Errorf("interpreted with a generic package: %s", got)
	}
	if Owner(pkgs, "fullstack/web/router.go") != "" {
		t.Errorf("Owner without directories")
	}
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		pat, ip string
		ok      bool
	}{
		{"fullstack/...", "fullstack", true},
		{"fullstack/...", "fullstack/web", true},
		{"fullstack/...", "fullstackx", false},
		{"fullstack/*", "fullstack/web", true},
		{"passport", "passport", true},
		{"passport", "passport/jwt", false},
	} {
		if Match(c.pat, c.ip) != c.ok {
			t.Errorf("Match(%q, %q) != %v", c.pat, c.ip, c.ok)
		}
	}
}

func TestNeedsReplan(t *testing.T) {
	files := map[string]string{
		"a.go": "package app\n\nimport (\n\t\"fmt\"\n\t\"fullstack/web\"\n)\n",
		"b.go": "package app\n\nimport \"github.com/new/dep\"\n",
		"c.go": "package app\n\nfunc broken( {\n",
	}
	read := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, os.ErrNotExist
	}
	plan := Plan{Interpreted: []string{"app", "fullstack/web"}}
	known := plan.Known(map[string]bool{"fmt": true})
	for _, c := range []struct {
		changed []string
		want    bool
	}{
		{[]string{"a.go"}, false},
		{[]string{"a.go", "gone.go"}, false},
		{[]string{"c.go"}, false}, // a syntax error is the interpreter's to report
		{[]string{"b.go"}, true},
		{[]string{"gtr.json"}, true},
		{[]string{"x_amd64.s"}, true},
	} {
		if got := NeedsReplan(c.changed, known, read); got != c.want {
			t.Errorf("NeedsReplan(%v) = %v", c.changed, got)
		}
	}
	_ = errors.New
}

func TestWorkUses(t *testing.T) {
	got := workUses([]byte("go 1.26\n\nuse (\n\t./core\n\t\"./my app\" // x\n)\nuse ./single\n"))
	if strings.Join(got, "|") != "./core|./my app|./single" {
		t.Fatalf("%q", got)
	}
}
