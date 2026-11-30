// Package devhost prepares the interpreted tier of gtr dev (ADR-0013): it
// decides which packages of a program run from source and which are
// compiled into a per-project host program, and builds that host on the
// gtr-devhost engine.
package devhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Package is one package of `go list -deps -json`.
type Package struct {
	ImportPath string
	Name       string
	Dir        string
	Standard   bool
	Imports    []string
	GoFiles    []string
	SFiles     []string
	CgoFiles   []string
	Module     *Module
	Error      *struct{ Err string }

	// Generic: the package declares exported generic functions or types
	// (set by MarkGeneric). The host exports those as source, which breaks
	// type identity in packages with many types, so the project's own
	// generic packages run from source instead (ADR-0013 §3).
	Generic bool `json:"-"`
}

// MarkGeneric sets Package.Generic by parsing the Go files of the
// non-standard packages.
func MarkGeneric(pkgs []Package) {
	fset := token.NewFileSet()
	for i := range pkgs {
		q := &pkgs[i]
		if q.Standard {
			continue
		}
		for _, f := range append(append([]string(nil), q.GoFiles...), q.CgoFiles...) {
			file, err := parser.ParseFile(fset, filepath.Join(q.Dir, f), nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			if declaresGeneric(file) {
				q.Generic = true
				break
			}
		}
	}
}

func declaresGeneric(f *ast.File) bool {
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Type.TypeParams != nil && d.Type.TypeParams.NumFields() > 0 && d.Name.IsExported() {
				return true
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				if ts, ok := sp.(*ast.TypeSpec); ok && ts.TypeParams != nil && ts.TypeParams.NumFields() > 0 && ts.Name.IsExported() {
					return true
				}
			}
		}
	}
	return false
}

// Module is the module of a listed package.
type Module struct {
	Path    string
	Version string
	Dir     string
	Main    bool
}

// Plan says how a program is split between the interpreter and the host.
type Plan struct {
	Main        string   // import path of the main package
	Interpreted []string // run from source: the code being worked on
	Compiled    []string // non-standard packages compiled into the host
	Boundary    []string // compiled packages imported by interpreted ones: the host exports them
	Generic     []string // the boundary packages with generics (exported as source)
	// Modules of the boundary packages: module path → version ("" for a
	// workspace or replaced module without one).
	Modules map[string]string
	// Reason is set when the program cannot be interpreted (then the
	// native tier alone runs it).
	Reason string
}

// Rules move packages across the default line (gtr.json dev.interpret and
// dev.compile, import-path patterns with Go's "/..." suffix). Compile wins.
type Rules struct {
	Interpret []string
	Compile   []string
}

// Match reports whether an import path matches a pattern: an exact path,
// "x/..." for x and everything under it, or a path.Match pattern.
func Match(pattern, importPath string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "/..."); ok {
		return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
	}
	if ok, _ := path.Match(pattern, importPath); ok {
		return true
	}
	return pattern == importPath
}

func matchAny(patterns []string, p string) bool {
	for _, pat := range patterns {
		if Match(pat, p) {
			return true
		}
	}
	return false
}

// NewPlan splits the program (pkgs as listed from main) by ADR-0013 §3.
// own reports whether a module is the code being worked on (the project,
// workspace members, file: and linked packages): only its packages can run
// from source, and not those with assembly or cgo. hot picks the packages
// to interpret: the main package's module and what was edited lately. A
// package that imports an interpreted one is interpreted too (compiled code
// cannot import interpreted code), and everything else is compiled into the
// host together with all of its imports.
func NewPlan(pkgs []Package, main string, own func(Module) bool, hot func(Package) bool, rules Rules) Plan {
	byPath := map[string]*Package{}
	for i := range pkgs {
		byPath[pkgs[i].ImportPath] = &pkgs[i]
	}
	p := Plan{Main: main, Modules: map[string]string{}}
	interpretable := func(q *Package) bool {
		if q.Standard || q.ImportPath == "C" {
			return false
		}
		if len(q.SFiles) > 0 || len(q.CgoFiles) > 0 || imports(*q, "C") || matchAny(rules.Compile, q.ImportPath) {
			return false
		}
		return (q.Module != nil && own(*q.Module)) || matchAny(rules.Interpret, q.ImportPath)
	}
	// R: hot packages, everything that imports one, and the internal
	// packages they import (the host cannot import another module's internal
	// packages), until nothing changes.
	inR := map[string]bool{}
	for i := range pkgs {
		q := &pkgs[i]
		if interpretable(q) && (q.ImportPath == main || hot(*q) || q.Generic || matchAny(rules.Interpret, q.ImportPath)) {
			inR[q.ImportPath] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range pkgs {
			q := &pkgs[i]
			if inR[q.ImportPath] {
				for _, imp := range q.Imports {
					if d := byPath[imp]; d != nil && !inR[imp] && isInternal(imp) && interpretable(d) {
						inR[imp], changed = true, true
					}
				}
				continue
			}
			if !interpretable(q) {
				continue
			}
			for _, imp := range q.Imports {
				if inR[imp] {
					inR[q.ImportPath], changed = true, true
					break
				}
			}
		}
	}
	compiled := map[string]bool{}
	var mark func(string)
	mark = func(ip string) {
		q := byPath[ip]
		if q == nil || q.Standard || compiled[ip] {
			return
		}
		compiled[ip] = true
		for _, imp := range q.Imports {
			mark(imp)
		}
	}
	for _, q := range pkgs {
		if !q.Standard && q.ImportPath != "C" && !inR[q.ImportPath] {
			mark(q.ImportPath)
		}
	}
	for _, q := range pkgs {
		if q.Standard || q.ImportPath == "C" {
			continue
		}
		if compiled[q.ImportPath] {
			p.Compiled = append(p.Compiled, q.ImportPath)
		} else {
			p.Interpreted = append(p.Interpreted, q.ImportPath)
		}
	}
	if compiled[main] {
		m := byPath[main]
		switch {
		case m != nil && (len(m.CgoFiles) > 0 || imports(*m, "C")):
			p.Reason = "the main package uses cgo"
		case m != nil && len(m.SFiles) > 0:
			p.Reason = "the main package has assembly"
		default:
			p.Reason = "the main package is not part of the code being worked on (dev.compile, or not a workspace member)"
		}
		return p
	}
	boundary := map[string]bool{}
	for _, ip := range p.Interpreted {
		for _, imp := range byPath[ip].Imports {
			if compiled[imp] {
				boundary[imp] = true
			}
		}
	}
	for b := range boundary {
		p.Boundary = append(p.Boundary, b)
		q := byPath[b]
		if q.Generic {
			p.Generic = append(p.Generic, b)
		}
		if q.Module != nil && !q.Module.Main { // workspace modules need no requirement
			p.Modules[q.Module.Path] = q.Module.Version
		}
		if isInternal(b) {
			p.Reason = fmt.Sprintf("%s is an internal package that must be compiled (assembly or cgo), so the host cannot export it", b)
		}
	}
	sort.Strings(p.Interpreted)
	sort.Strings(p.Compiled)
	sort.Strings(p.Boundary)
	sort.Strings(p.Generic)
	return p
}

// HotSet is the packages edited lately, which run from source (ADR-0013 §3).
// It is kept per project in ~/.gtr/dev/hot/<hash>.json, so the next gtr dev
// starts with the same split.
type HotSet struct {
	path     string
	Packages map[string]string `json:"packages"` // import path → last edit (RFC 3339)
}

// HotFile is where the hot set of a project directory lives.
func HotFile(gtrHome, projectDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(projectDir)))
	return filepath.Join(gtrHome, "dev", "hot", hex.EncodeToString(sum[:])[:12]+".json")
}

// LoadHot reads a hot set; packages not edited for maxAge are dropped, so
// they are compiled again.
func LoadHot(path string, maxAge time.Duration, now time.Time) *HotSet {
	h := &HotSet{path: path, Packages: map[string]string{}}
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, h)
	}
	if h.Packages == nil {
		h.Packages = map[string]string{}
	}
	for p, t := range h.Packages {
		if at, err := time.Parse(time.RFC3339, t); err != nil || now.Sub(at) > maxAge {
			delete(h.Packages, p)
		}
	}
	return h
}

// Has reports whether a package is hot.
func (h *HotSet) Has(importPath string) bool {
	_, ok := h.Packages[importPath]
	return ok
}

// Add marks packages edited now and saves the set; it reports whether a
// package was new to it.
func (h *HotSet) Add(now time.Time, importPaths ...string) bool {
	added := false
	for _, p := range importPaths {
		if !h.Has(p) {
			added = true
		}
		h.Packages[p] = now.UTC().Format(time.RFC3339)
	}
	if h.path != "" {
		os.MkdirAll(filepath.Dir(h.path), 0o755)
		data, _ := json.MarshalIndent(h, "", "  ")
		os.WriteFile(h.path, append(data, '\n'), 0o644)
	}
	return added
}

// Owner maps a changed file to the listed package that has it (by
// directory); "" when no listed package lives there.
func Owner(pkgs []Package, file string) string {
	dir := filepath.Dir(file)
	for _, q := range pkgs {
		if q.Dir == dir {
			return q.ImportPath
		}
	}
	return ""
}

func imports(p Package, path string) bool {
	for _, i := range p.Imports {
		if i == path {
			return true
		}
	}
	return false
}

func isInternal(p string) bool {
	return strings.HasPrefix(p, "internal/") || strings.Contains(p, "/internal/") || strings.HasSuffix(p, "/internal")
}

// List runs `go list -deps -json` for pkg in dir with env (gtr's go
// environment) and decodes the stream.
func List(ctx context.Context, dir string, env []string, tags []string, pkg string) ([]Package, error) {
	args := []string{"list", "-deps", "-json=ImportPath,Name,Dir,Standard,Imports,GoFiles,SFiles,CgoFiles,Module,Error"}
	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}
	args = append(args, pkg)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir, cmd.Env = dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return decodeList(bytes.NewReader(out))
}

func decodeList(r io.Reader) ([]Package, error) {
	dec := json.NewDecoder(r)
	var pkgs []Package
	for {
		var p Package
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

// Known is what a plan already covers: every package a change may import
// without a new plan.
func (p Plan) Known(std map[string]bool) map[string]bool {
	k := map[string]bool{}
	for s := range std {
		k[s] = true
	}
	for _, l := range [][]string{p.Interpreted, p.Boundary} {
		for _, x := range l {
			k[x] = true
		}
	}
	return k
}

// NeedsReplan reports whether changed files can make the plan stale: a file
// other than Go source (gtr.json, go.mod, assembly, C), or a Go file that
// imports a package the plan does not know (a new dependency, a new
// package). Deleted files and unchanged imports keep the plan.
func NeedsReplan(changed []string, known map[string]bool, read func(string) ([]byte, error)) bool {
	fset := token.NewFileSet()
	for _, f := range changed {
		if !strings.HasSuffix(f, ".go") {
			return true
		}
		src, err := read(f)
		if err != nil {
			continue // deleted
		}
		file, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			continue // a syntax error: the interpreter reports it
		}
		for _, imp := range file.Imports {
			ip := strings.Trim(imp.Path.Value, "\"`")
			if ip == "C" {
				return true
			}
			if !known[ip] {
				return true
			}
		}
	}
	return false
}
