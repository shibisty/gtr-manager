package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gtr-manager/internal/devhost"
	"gtr-manager/internal/goenv"
	"gtr-manager/internal/home"
	"gtr-manager/internal/install"
	"gtr-manager/internal/lock"
	"gtr-manager/internal/manifest"
	"gtr-manager/internal/spec"
)

// devConfig is the "dev" block of gtr.json (ADR-0013 §9).
type devConfig struct {
	Mode        string   `json:"mode"`        // tiered (default), interp, native
	Addr        string   `json:"addr"`        // where gtr listens (default: AddrEnv's value, else :8080)
	AddrEnv     string   `json:"addrEnv"`     // the variable the program reads its address from (HTTP_ADDR)
	Proxy       *bool    `json:"proxy"`       // default: whether the program imports net/http
	Swap        string   `json:"swap"`        // overlap (default) or stop-first
	Wait        string   `json:"wait"`        // how long a request waits for an instance (30s)
	StopTimeout string   `json:"stopTimeout"` // graceful stop before a kill (5s)
	Interpret   []string `json:"interpret"`   // also run these packages from source
	Compile     []string `json:"compile"`     // compile these into the host
}

func loadDevConfig(m *manifest.Manifest) (devConfig, error) {
	var c devConfig
	if raw := m.Raw("dev"); raw != nil {
		if err := json.Unmarshal(raw, &c); err != nil {
			return c, fmt.Errorf("gtr.json: dev: %w", err)
		}
	}
	switch c.Mode {
	case "", "tiered", "interp", "native":
	default:
		return c, fmt.Errorf("gtr.json: dev.mode: %q is not tiered, interp or native", c.Mode)
	}
	switch c.Swap {
	case "", "overlap", "stop-first":
	default:
		return c, fmt.Errorf("gtr.json: dev.swap: %q is not overlap or stop-first", c.Swap)
	}
	for name, v := range map[string]string{"wait": c.Wait, "stopTimeout": c.StopTimeout} {
		if v == "" {
			continue
		}
		if _, err := time.ParseDuration(v); err != nil {
			return c, fmt.Errorf("gtr.json: dev.%s: %q is not a duration (30s, 1m)", name, v)
		}
	}
	return c, nil
}

func durationOr(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

const devUsage = "usage: gtr dev [--mode tiered|interp|native] [--no-env] [--no-proxy] [-- program arguments]"

// Dev runs the package and keeps it current while files change (ADR-0010
// §2, ADR-0013). In the tiered mode a change starts at once in the
// interpreter (the project's own packages run from source; everything else
// is compiled into a host program), while go build runs in the background;
// the native build takes over when it is ready. A program that serves HTTP
// runs behind gtr, which holds its address: requests wait while a new
// version starts and get an error page when the newest code is broken.
//
//	gtr dev                        build.entry of gtr.json (default .)
//	gtr dev --mode native          build and restart only
//	gtr dev -- --port 8080         arguments for the program
func Dev(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runDev(ctx, args)
}

func runDev(ctx context.Context, args []string) error {
	var progArgs []string
	dotenv, noProxy, mode := true, false, ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			progArgs = args[i+1:]
			i = len(args)
		case a == "--no-env":
			dotenv = false
		case a == "--no-proxy":
			noProxy = true
		case a == "--mode" && i+1 < len(args):
			mode = args[i+1]
			i++
		case strings.HasPrefix(a, "--mode="):
			mode = strings.TrimPrefix(a, "--mode=")
		default:
			return fmt.Errorf("unknown argument %q; %s", a, devUsage)
		}
	}
	pkgs, err := packages(false)
	if err != nil {
		return err
	}
	if len(pkgs) != 1 {
		return errors.New("gtr dev runs one package: run it in the member to develop (the workspace root has no Go code)")
	}
	p := pkgs[0]
	c, err := loadBuildConfig(p.M)
	if err != nil {
		return err
	}
	dc, err := loadDevConfig(p.M)
	if err != nil {
		return err
	}
	if mode == "" {
		mode = dc.Mode
	}
	switch mode {
	case "":
		mode = "tiered"
	case "tiered", "interp", "native":
	default:
		return fmt.Errorf("--mode %q: tiered, interp or native", mode)
	}
	s := &devSession{p: p, c: c, dc: dc, mode: mode, dotenv: dotenv, progArgs: progArgs}
	if err := s.setup(noProxy); err != nil {
		return err
	}
	return s.run(ctx)
}

// devSession is one gtr dev run. Its state is owned by the goroutine of run;
// builds, instances and the watcher report back through events.
type devSession struct {
	p        pkgDir
	c        buildConfig
	dc       devConfig
	mode     string
	dotenv   bool
	progArgs []string

	entry, name, binDir string
	root                string // where gtr.lock is: the workspace root or the project
	watch               []string
	addrEnv, addrValue  string // the program's address variable and its value as configured
	listen              string // gtr's address ("" without the proxy)
	wait, stopTimeout   time.Duration

	proxy  *devProxy
	events chan devEvent
	ctx    context.Context

	gen       int
	genCancel context.CancelFunc
	changedAt time.Time
	alive     map[*devInstance]bool
	current   *devInstance // without the proxy: the running instance
	usedBins  map[string]bool
	nativeRun map[int]bool   // generations whose native build is running
	interpGen map[int]string // generations the interpreter ran: "started" or "failed"
	checked   map[int]string // without the proxy: native binaries built only to check the code

	engine    *devhost.Engine
	host      *devhost.Host
	interp    map[string]bool // packages the host runs from source
	hot       *devhost.HotSet
	own       map[string]bool // module paths of the code being worked on
	det       *devDetector
	known     map[string]bool
	std       map[string]bool
	hostBusy  bool
	hostAgain bool
	interpOff string // why the interpreter is not used now
}

type devEvent struct {
	kind    string // change, built, ready, exited, host, slow
	gen     int
	paths   []string
	bin     string
	err     error
	output  string
	inst    *devInstance
	host    *devhost.Host
	elapsed time.Duration
}

type devInstance struct {
	tier     string // interp or native
	gen      int
	cmd      *exec.Cmd
	addr     string
	bin      string
	report   string
	out      *tailBuffer
	proxy    http.Handler
	exited   chan struct{}
	err      error
	started  time.Time
	stopping bool
	ready    bool
}

func (s *devSession) setup(noProxy bool) error {
	s.entry = s.c.Entry
	if s.entry == "" {
		s.entry = "."
	}
	if !strings.HasPrefix(s.entry, ".") {
		s.entry = "./" + s.entry
	}
	s.name = s.c.Output
	if s.name == "" {
		s.name = s.p.M.Name
	}
	s.name = strings.ReplaceAll(spec.Module(s.name), "/", "-")
	if runtime.GOOS == "windows" {
		s.name += ".exe"
	}
	s.binDir = filepath.Join(s.p.Dir, "build", "dev")
	if err := os.MkdirAll(s.binDir, 0o755); err != nil {
		return err
	}
	s.root = s.p.Dir
	s.watch = []string{s.p.Dir}
	if root, member, err := install.FindRoot(s.p.Dir); err == nil {
		s.root = root
		if member != "" {
			if rm, err := manifest.Load(filepath.Join(root, manifest.FileName)); err == nil {
				if members, err := install.Members(root, rm, nil); err == nil {
					for _, mem := range members {
						if mem.Abs != s.p.Dir {
							s.watch = append(s.watch, mem.Abs)
						}
					}
				}
			}
		}
	}
	// file: and linked packages are the code being worked on too.
	for _, d := range s.ownDirs() {
		if !containsDir(s.watch, d) {
			s.watch = append(s.watch, d)
		}
	}
	s.wait = durationOr(s.dc.Wait, 30*time.Second)
	s.stopTimeout = durationOr(s.dc.StopTimeout, 5*time.Second)
	s.addrEnv = s.dc.AddrEnv
	if s.addrEnv == "" {
		s.addrEnv = "HTTP_ADDR"
	}
	proxy := !noProxy
	if proxy && s.dc.Proxy != nil {
		proxy = *s.dc.Proxy
	} else if proxy {
		out, err := goOutput(s.p.Dir, "list", "-deps", "-f", `{{if eq .ImportPath "net/http"}}http{{end}}`, s.entry)
		proxy = err == nil && strings.Contains(out, "http")
	}
	if proxy {
		s.addrValue = s.dc.Addr
		if s.addrValue == "" {
			s.addrValue = os.Getenv(s.addrEnv)
		}
		if s.addrValue == "" && s.dotenv {
			if env, err := loadDotenv(envDirs(s.p.Dir)...); err == nil {
				for _, kv := range env {
					if k, v, ok := strings.Cut(kv, "="); ok && k == s.addrEnv {
						s.addrValue = v
					}
				}
			}
		}
		if s.addrValue == "" {
			s.addrValue = ":8080"
		}
		s.listen = s.addrValue
		if isPort(s.listen) {
			s.listen = ":" + s.listen
		}
	}
	return nil
}

func containsDir(list []string, d string) bool {
	for _, x := range list {
		if x == d || strings.HasPrefix(d, x+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func isPort(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n < 65536
}

// ownDirs are the directories of file: and linked packages of the
// project (resolved through gtr_modules).
func (s *devSession) ownDirs() []string {
	var out []string
	l, err := lock.Load(filepath.Join(s.root, lock.FileName))
	if err != nil {
		return nil
	}
	for name, e := range l.Packages {
		if !strings.HasPrefix(e.Source, "file:") {
			continue
		}
		d := filepath.Join(s.root, install.ModulesDir, filepath.FromSlash(name))
		if real, err := filepath.EvalSymlinks(d); err == nil {
			out = append(out, real)
		}
	}
	if links, err := install.LoadLinks(filepath.Join(s.root, filepath.FromSlash(install.LinksFile))); err == nil {
		for _, d := range links {
			if !filepath.IsAbs(d) {
				d = filepath.Join(s.root, d)
			}
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// ownModules are the module paths of the code being worked on (ADR-0013
// §3): the project, workspace members, file: and linked packages.
func (s *devSession) ownModules() map[string]bool {
	own := map[string]bool{}
	if s.p.M != nil && s.p.M.Name != "" {
		own[spec.Module(s.p.M.Name)] = true
	}
	if rm, err := manifest.Load(filepath.Join(s.root, manifest.FileName)); err == nil {
		if rm.Name != "" {
			own[spec.Module(rm.Name)] = true
		}
		if members, err := install.Members(s.root, rm, nil); err == nil {
			for _, m := range members {
				if m.Manifest != nil && m.Manifest.Name != "" {
					own[spec.Module(m.Manifest.Name)] = true
				}
			}
		}
	}
	if l, err := lock.Load(filepath.Join(s.root, lock.FileName)); err == nil {
		for name, e := range l.Packages {
			if strings.HasPrefix(e.Source, "file:") {
				own[spec.Module(name)] = true
			}
		}
	}
	if links, err := install.LoadLinks(filepath.Join(s.root, filepath.FromSlash(install.LinksFile))); err == nil {
		for name := range links {
			own[spec.Module(name)] = true
		}
	}
	return own
}

func (s *devSession) logf(format string, args ...any) {
	fmt.Fprintf(Stderr, "gtr: "+format+"\n", args...)
}

func (s *devSession) run(ctx context.Context) error {
	s.ctx = ctx
	s.events = make(chan devEvent, 32)
	s.alive = map[*devInstance]bool{}
	s.usedBins = map[string]bool{}
	s.nativeRun = map[int]bool{}
	s.interpGen = map[int]string{}
	s.checked = map[int]string{}
	s.own = s.ownModules()
	s.det = &devDetector{watch: s.watch, base: snapshot(s.watch), onChange: func(paths []string) {
		if s.proxy != nil {
			s.proxy.markPending() // before anyone can be served the old version
		}
		s.send(devEvent{kind: "change", paths: paths})
	}}
	if l, err := home.New(); err == nil {
		s.hot = devhost.LoadHot(devhost.HotFile(l.Root, s.p.Dir), 14*24*time.Hour, time.Now())
	} else {
		s.hot = devhost.LoadHot("", 0, time.Now())
	}
	var srv *http.Server
	if s.listen != "" {
		l, err := net.Listen("tcp", s.listen)
		if err != nil {
			return fmt.Errorf("gtr dev listens on %s (%s): %w; set dev.addr or %s", s.listen, s.addrEnv, err, s.addrEnv)
		}
		s.proxy = newDevProxy(s.wait)
		// A request right after a save must see it: check before serving
		// (the watcher polls only every 400 ms).
		s.proxy.check = func(arrived time.Time, asset bool) {
			// A page's styles, scripts and images right after it reuse a
			// fresh snapshot: walking the tree once per asset is slow on
			// Windows (Defender) with large static folders.
			if asset && s.det.fresh(devCheckFresh) {
				return
			}
			s.det.check(50*time.Millisecond, arrived)
		}
		srv = &http.Server{Handler: s.proxy, ReadHeaderTimeout: 30 * time.Second}
		go srv.Serve(l)
		s.logf("serving %s, the program runs behind it (mode %s)", displayURL(l.Addr().String(), s.listen), s.mode)
	} else {
		s.logf("mode %s", s.mode)
	}
	defer func() {
		if srv != nil {
			sctx, cancel := context.WithTimeout(context.Background(), time.Second)
			srv.Shutdown(sctx)
			cancel()
		}
		s.stopAll()
	}()
	go s.watcher(ctx)
	if s.mode != "native" {
		s.requestHost()
	}
	s.newGeneration(nil)
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(Stderr, "\ngtr: stopped")
			return nil
		case ev := <-s.events:
			s.handle(ev)
		}
	}
}

func displayURL(actual, configured string) string {
	host, port, err := net.SplitHostPort(actual)
	if err != nil {
		return actual
	}
	if h, _, _ := net.SplitHostPort(configured); h == "" || h == "0.0.0.0" || h == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (s *devSession) send(ev devEvent) {
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *devSession) watcher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
		s.det.check(pollInterval, time.Time{})
	}
}

// devDetector finds changed files for the watcher and, before a request
// is served, for the proxy. onChange runs under its lock, so a request
// that checks after another check found a change sees the proxy pending.
type devDetector struct {
	mu       sync.Mutex
	watch    []string
	base     map[string]stamp
	started  time.Time // when the last check took its snapshot
	onChange func([]string)
}

// fresh says whether the last check took its snapshot less than d ago.
func (d *devDetector) fresh(age time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.started.IsZero() && time.Since(d.started) < age
}

// devCheckFresh: a page's asset skips the check when the last snapshot is
// younger than this.
const devCheckFresh = 300 * time.Millisecond

// check returns the files changed since the last check once they settle
// (unchanged for settle; an editor may write in steps), or nil. A check for
// a request that arrived before the last snapshot was taken returns nil at
// once: that snapshot already saw whatever was saved before the request.
func (d *devDetector) check(settle time.Duration, arrived time.Time) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !arrived.IsZero() && d.started.After(arrived) {
		return nil
	}
	d.started = time.Now()
	now := snapshot(d.watch)
	if len(changed(d.base, now)) == 0 {
		return nil
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		time.Sleep(settle)
		settled := snapshot(d.watch)
		stable := len(changed(now, settled)) == 0
		now = settled
		if stable {
			break
		}
	}
	diff := changed(d.base, now)
	d.base = now
	if len(diff) > 0 && d.onChange != nil {
		d.onChange(diff)
	}
	return diff
}

func (s *devSession) handle(ev devEvent) {
	switch ev.kind {
	case "change":
		s.logf("changed %s", relPaths(s.p.Dir, ev.paths))
		s.newGeneration(ev.paths)
	case "built":
		s.onBuilt(ev)
	case "ready":
		s.onReady(ev.inst)
	case "exited":
		s.onExited(ev.inst)
	case "host":
		s.onHost(ev)
	case "slow":
		if s.alive[ev.inst] && !ev.inst.ready && ev.inst.gen == s.gen {
			s.logf("the program has not opened %s=%s after %s; does it read %s? (gtr.json dev.addrEnv, or dev.proxy: false)",
				s.addrEnv, ev.inst.addr, s.wait, s.addrEnv)
		}
	}
}

// newGeneration starts what a change (or the start, paths nil) needs.
func (s *devSession) newGeneration(paths []string) {
	s.gen++
	gen := s.gen
	s.changedAt = time.Now()
	for g, bin := range s.checked {
		delete(s.usedBins, bin)
		delete(s.checked, g)
	}
	if s.genCancel != nil {
		s.genCancel()
	}
	var gctx context.Context
	gctx, s.genCancel = context.WithCancel(s.ctx)
	if s.proxy != nil {
		s.proxy.starting(gen)
	}
	interp := false
	if s.mode != "native" && s.host != nil {
		promote, touched := s.edited(paths)
		if len(touched) > 0 {
			s.hot.Add(time.Now(), touched...)
		}
		switch {
		case len(promote) > 0:
			s.hot.Add(time.Now(), promote...)
			s.logf("%s will run from source from now on; rebuilding the host, go build serves meanwhile", strings.Join(promote, ", "))
			s.host = nil
			s.requestHost()
		case paths != nil && devhost.NeedsReplan(paths, s.known, os.ReadFile):
			s.logf("the change reaches outside the interpreted code; rebuilding the host, go build serves meanwhile")
			s.host = nil
			s.requestHost()
		default:
			interp = true
		}
	}
	if interp {
		s.startInterp(gen)
	}
	if s.mode != "interp" || s.interpOff != "" {
		s.startNativeBuild(gctx, gen)
	}
}

// edited sorts the packages of changed Go files: promote are compiled
// packages of the project (they become hot and need a new host), touched
// are interpreted ones (their hot time is refreshed).
func (s *devSession) edited(paths []string) (promote, touched []string) {
	if s.host == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	for _, f := range paths {
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		ip := devhost.Owner(s.host.Pkgs, f)
		if ip == "" || seen[ip] {
			continue
		}
		seen[ip] = true
		if s.interp[ip] {
			touched = append(touched, ip)
			continue
		}
		for _, q := range s.host.Pkgs {
			if q.ImportPath == ip && q.Module != nil && s.own[q.Module.Path] {
				promote = append(promote, ip)
			}
		}
	}
	return promote, touched
}

func (s *devSession) startNativeBuild(ctx context.Context, gen int) {
	bin := s.freeBin()
	s.usedBins[bin] = true
	s.nativeRun[gen] = true
	args := []string{"build", "-o", bin}
	if len(s.c.Tags) > 0 {
		args = append(args, "-tags", strings.Join(s.c.Tags, ","))
	}
	args = append(args, s.entry)
	cgo := "0"
	if s.c.Cgo {
		cgo = "1"
	}
	go func() {
		start := time.Now()
		cmd := goCommand(ctx, s.p.Dir, []string{"CGO_ENABLED=" + cgo}, args...)
		var out tailBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		s.send(devEvent{kind: "built", gen: gen, bin: bin, err: err, output: out.String(), elapsed: time.Since(start)})
	}()
}

// freeBin picks a binary name no running instance or build uses (Windows
// cannot overwrite a running .exe).
func (s *devSession) freeBin() string {
	for i := 0; ; i++ {
		bin := filepath.Join(s.binDir, fmt.Sprintf("%d-%s", i, s.name))
		if !s.usedBins[bin] {
			return bin
		}
	}
}

func (s *devSession) onBuilt(ev devEvent) {
	delete(s.nativeRun, ev.gen)
	if ev.gen != s.gen {
		delete(s.usedBins, ev.bin)
		return
	}
	if ev.err != nil {
		delete(s.usedBins, ev.bin)
		if s.ctx.Err() != nil {
			return
		}
		fmt.Fprint(Stderr, ev.output)
		s.logf("build failed; waiting for changes")
		if s.proxy != nil {
			s.stop(s.proxy.fail(&devPage{Gen: ev.gen, Tier: "native", Title: "go build failed", Items: parseGoErrors(ev.output, s.p.Dir), Output: ev.output}))
		}
		return
	}
	if s.proxy == nil && s.mode == "tiered" && s.interpGen[ev.gen] == "started" {
		// Without the proxy the native build only checks the code: running
		// the program again would repeat its work. The binary is kept in
		// case the interpreter turns out unable to load the code.
		s.checked[ev.gen] = ev.bin
		s.logf("go build ok (%s)", ev.elapsed.Round(10*time.Millisecond))
		return
	}
	if s.proxy == nil {
		s.logf("built in %s", ev.elapsed.Round(10*time.Millisecond))
	}
	s.startInstance("native", ev.gen, ev.bin)
}

func (s *devSession) startInterp(gen int) {
	s.interpGen[gen] = "started"
	s.startInstance("interp", gen, "")
}

func (s *devSession) startInstance(tier string, gen int, bin string) {
	if s.proxy == nil || s.dc.Swap == "stop-first" {
		s.stopAllWait()
	}
	inst := &devInstance{tier: tier, gen: gen, bin: bin, out: &tailBuffer{}, exited: make(chan struct{}), started: time.Now()}
	var env []string
	if s.dotenv {
		var err error
		if env, err = loadDotenv(envDirs(s.p.Dir)...); err != nil {
			s.logf("%v", err)
		}
	}
	env = withDefaults(os.Environ(), env)
	if s.proxy != nil {
		addr, err := freeAddr()
		if err != nil {
			s.logf("%v", err)
			return
		}
		inst.addr = addr
		v := addr
		if isPort(s.addrValue) {
			_, v, _ = net.SplitHostPort(addr)
		}
		env = append(withoutKey(env, s.addrEnv), s.addrEnv+"="+v)
	}
	env = append(withoutKey(env, "GTR_DEV_TIER"), "GTR_DEV_TIER="+tier)
	var cmd *exec.Cmd
	if tier == "interp" {
		inst.report = filepath.Join(s.host.Dir, fmt.Sprintf("report-%d.json", gen))
		os.Remove(inst.report)
		args := []string{"-dir", s.p.Dir, "-report", inst.report}
		if len(s.c.Tags) > 0 {
			args = append(args, "-tags", strings.Join(s.c.Tags, ","))
		}
		cmd = exec.Command(s.host.Bin, append(append(args, "--"), s.progArgs...)...)
		// The interpreter lists packages with the go command, as gtr runs it.
		env = goenv.Env(env, goenv.FindWork(s.p.Dir))
	} else {
		cmd = exec.Command(bin, s.progArgs...)
	}
	cmd.Dir = s.p.Dir
	cmd.Env = append(withoutKey(env, "PWD"), "PWD="+s.p.Dir)
	cmd.Stdout = io.MultiWriter(Stdout, inst.out)
	cmd.Stderr = io.MultiWriter(Stderr, inst.out)
	if s.proxy == nil {
		cmd.Stdin = Stdin
	}
	devProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		s.logf("starting the program: %v", err)
		delete(s.usedBins, bin)
		return
	}
	inst.cmd = cmd
	devAdopt(cmd.Process) // Windows: it goes when gtr dev goes, even killed
	s.alive[inst] = true
	go func() {
		inst.err = cmd.Wait()
		close(inst.exited)
		s.send(devEvent{kind: "exited", inst: inst})
	}()
	if s.proxy == nil {
		s.current = inst
		inst.ready = true
		return
	}
	inst.proxy = newInstanceProxy(inst)
	go s.awaitReady(inst)
}

// awaitReady reports the instance ready once its port accepts connections.
func (s *devSession) awaitReady(inst *devInstance) {
	slow := time.NewTimer(s.wait)
	defer slow.Stop()
	for {
		if c, err := net.DialTimeout("tcp", inst.addr, 200*time.Millisecond); err == nil {
			c.Close()
			s.send(devEvent{kind: "ready", inst: inst})
			return
		}
		select {
		case <-inst.exited:
			return
		case <-s.ctx.Done():
			return
		case <-slow.C:
			s.send(devEvent{kind: "slow", inst: inst})
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func (s *devSession) onReady(inst *devInstance) {
	if !s.alive[inst] || inst.stopping {
		return
	}
	inst.ready = true
	cur, _, _, _, _ := s.proxy.state()
	switch {
	case inst.gen < s.gen:
		s.stop(inst) // a newer change is on its way
		return
	case cur != nil && cur.gen == inst.gen && cur.tier == "native" && inst.tier == "interp":
		s.stop(inst) // the native build was faster
		return
	}
	prev := s.proxy.serve(inst)
	if prev != nil && prev != inst {
		s.stop(prev)
	}
	since := time.Since(s.changedAt).Round(10 * time.Millisecond)
	if inst.tier == "interp" {
		s.logf("interpreted version serving (%s after the change)", since)
	} else if prev != nil && prev.tier == "interp" && prev.gen == inst.gen {
		s.logf("native build took over (%s after the change)", since)
	} else {
		s.logf("serving (%s after the change)", since)
	}
}

func (s *devSession) onExited(inst *devInstance) {
	delete(s.alive, inst)
	if inst.bin != "" {
		delete(s.usedBins, inst.bin)
	}
	if s.current == inst {
		s.current = nil
	}
	if s.proxy != nil {
		s.proxy.gone(inst)
	}
	if inst.stopping || s.ctx.Err() != nil {
		return
	}
	code := exitCode(inst.err)
	if inst.tier == "interp" && code == 65 { // devhost.ExitLoad
		s.interpGen[inst.gen] = "failed"
		page := s.interpPage(inst)
		building := s.nativeRun[inst.gen]
		if building {
			s.logf("the interpreter cannot load this code; waiting for go build:")
		} else {
			s.logf("the interpreter cannot load this code:")
		}
		for _, it := range page.Items {
			fmt.Fprintf(Stderr, "  %s\n", itemString(it))
		}
		// The interpreter rejects some valid code (generics it cannot
		// export, assembly). While go build of the same code runs, its
		// verdict decides: it serves, or its own error page goes up, and
		// requests wait for it meanwhile. The interpreter's page goes up
		// only when nothing else will answer for this code (--mode interp).
		if s.proxy != nil && inst.gen == s.gen && !building && !s.nativeAlive(inst.gen) {
			s.stop(s.proxy.fail(page))
		}
		if bin := s.checked[inst.gen]; s.proxy == nil && bin != "" && inst.gen == s.gen {
			s.logf("go build could: running it")
			delete(s.checked, inst.gen)
			s.startInstance("native", inst.gen, bin)
		}
		return
	}
	if inst.tier == "interp" && !inst.ready && s.nativeRun[inst.gen] && inst.gen == s.gen {
		s.logf("the interpreter exited (code %d) before serving; waiting for go build", code)
		return
	}
	if s.proxy == nil {
		s.logf("the program exited (code %d); waiting for changes", code)
		return
	}
	if inst.gen != s.gen {
		return
	}
	title := fmt.Sprintf("The program exited (code %d)", code)
	if inst.tier == "interp" && code == 66 {
		title = "The program panicked (interpreted)"
	}
	s.logf("%s; waiting for changes", strings.ToLower(title[:1])+title[1:])
	s.proxy.fail(&devPage{Gen: inst.gen, Tier: inst.tier, Title: title, Output: inst.out.String()})
}

// interpPage reads the host's report of code it cannot load.
func (s *devSession) interpPage(inst *devInstance) *devPage {
	page := &devPage{Gen: inst.gen, Tier: "interp", Title: "The code does not compile", Output: inst.out.String()}
	var r struct {
		Error       string        `json:"error"`
		Diagnostics []devPageItem `json:"diagnostics"`
	}
	if data, err := os.ReadFile(inst.report); err == nil && json.Unmarshal(data, &r) == nil {
		page.Items = r.Diagnostics
		for i := range page.Items {
			if f := page.Items[i].File; f != "" && !filepath.IsAbs(f) {
				page.Items[i].File = filepath.Join(s.p.Dir, f)
			}
		}
		if len(page.Items) == 0 && r.Error != "" {
			page.Items = []devPageItem{{Msg: r.Error}}
		}
	}
	return page
}

func itemString(it devPageItem) string {
	if it.File == "" {
		return it.Msg
	}
	return fmt.Sprintf("%s:%d:%d: %s", it.File, it.Line, it.Col, it.Msg)
}

// parseGoErrors picks "file:line:col: msg" lines out of go build output.
func parseGoErrors(out, dir string) []devPageItem {
	var items []devPageItem
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		file, rest, ok := cutGoPos(line)
		if !ok {
			if len(items) > 0 && (strings.HasPrefix(line, "\t") || strings.HasPrefix(line, " ")) {
				items[len(items)-1].Msg += "\n" + line
			}
			continue
		}
		it := devPageItem{File: file, Msg: rest.msg, Line: rest.line, Col: rest.col}
		if !filepath.IsAbs(it.File) {
			it.File = filepath.Join(dir, it.File)
		}
		items = append(items, it)
	}
	return items
}

type goPos struct {
	line, col int
	msg       string
}

// cutGoPos splits "path.go:12:3: message" (the column is optional; Windows
// paths have a drive colon).
func cutGoPos(line string) (string, goPos, bool) {
	i := strings.Index(line, ".go:")
	if i < 0 {
		return "", goPos{}, false
	}
	file, rest := line[:i+3], line[i+4:]
	parts := strings.SplitN(rest, ":", 3)
	var p goPos
	var err error
	if p.line, err = strconv.Atoi(parts[0]); err != nil || len(parts) < 2 {
		return "", goPos{}, false
	}
	if len(parts) == 3 {
		if c, err := strconv.Atoi(parts[1]); err == nil {
			p.col, p.msg = c, strings.TrimSpace(parts[2])
		} else {
			p.msg = strings.TrimSpace(parts[1] + ":" + parts[2])
		}
	} else {
		p.msg = strings.TrimSpace(parts[1])
	}
	return strings.TrimSpace(file), p, true
}

func exitCode(err error) int {
	var ee interface{ ExitCode() int } // *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// nativeAlive says whether a native instance of gen runs (starting or serving).
func (s *devSession) nativeAlive(gen int) bool {
	for inst := range s.alive {
		if inst.tier == "native" && inst.gen == gen && !inst.stopping {
			return true
		}
	}
	return false
}

// stop asks an instance to stop and kills it after stopTimeout.
func (s *devSession) stop(inst *devInstance) {
	if inst == nil || inst.stopping || inst.cmd == nil {
		return
	}
	inst.stopping = true
	go func() {
		if err := devInterrupt(inst.cmd.Process); err != nil {
			inst.cmd.Process.Kill()
		}
		select {
		case <-inst.exited:
		case <-time.After(s.stopTimeout):
			inst.cmd.Process.Kill()
		}
	}()
}

func (s *devSession) stopAll() {
	for inst := range s.alive {
		s.stop(inst)
	}
	s.waitAll()
}

func (s *devSession) stopAllWait() {
	if len(s.alive) == 0 {
		return
	}
	s.stopAll()
	for inst := range s.alive {
		delete(s.alive, inst)
		if inst.bin != "" {
			delete(s.usedBins, inst.bin)
		}
	}
	s.current = nil
}

func (s *devSession) waitAll() {
	for inst := range s.alive {
		select {
		case <-inst.exited:
		case <-time.After(s.stopTimeout + time.Second):
		}
	}
}

// requestHost (re)plans and builds the host in the background.
func (s *devSession) requestHost() {
	if s.hostBusy {
		s.hostAgain = true
		return
	}
	s.hostBusy = true
	hot := map[string]bool{}
	for p := range s.hot.Packages {
		hot[p] = true
	}
	go func() {
		h, err := s.prepareHost(s.ctx, hot)
		s.send(devEvent{kind: "host", host: h, err: err})
	}()
}

func (s *devSession) onHost(ev devEvent) {
	s.hostBusy = false
	if s.hostAgain {
		s.hostAgain = false
		s.requestHost()
		return
	}
	if ev.err != nil {
		if s.ctx.Err() != nil {
			return
		}
		first := s.interpOff == ""
		s.interpOff = ev.err.Error()
		if first {
			s.logf("the interpreter is off: %s", s.interpOff)
			if s.mode == "tiered" {
				s.logf("gtr dev runs go build alone (--mode native hides this note)")
			}
		}
		if s.mode == "interp" {
			if s.proxy != nil {
				s.proxy.fail(&devPage{Gen: s.gen, Tier: "interp", Title: "The interpreter is not available", Output: s.interpOff})
			}
			if !s.nativeRun[s.gen] {
				gctx, cancel := context.WithCancel(s.ctx)
				s.genCancel = cancel
				s.startNativeBuild(gctx, s.gen)
			}
		}
		return
	}
	wasOff := s.interpOff != ""
	s.interpOff = ""
	if s.host == nil || s.host.Key != ev.host.Key || wasOff {
		s.logf("interpreter ready: changes run from source at once, go build takes over in the background")
	}
	s.host = ev.host
	if s.std == nil {
		s.std = map[string]bool{}
		if out, err := goOutput(s.p.Dir, "list", "std"); err == nil {
			for _, p := range strings.Fields(out) {
				s.std[p] = true
			}
		}
	}
	s.known = ev.host.Plan.Known(s.std)
	s.interp = map[string]bool{}
	for _, ip := range ev.host.Plan.Interpreted {
		s.interp[ip] = true
	}
	// Start the interpreter for the current generation if nothing serves it.
	served := false
	for inst := range s.alive {
		if inst.gen == s.gen && !inst.stopping {
			served = true
		}
	}
	if !served && (s.mode == "interp" || s.nativeRun[s.gen]) {
		s.startInterp(s.gen)
	}
}

// prepareHost returns the host for the current code: cached, or built.
func (s *devSession) prepareHost(ctx context.Context, hot map[string]bool) (*devhost.Host, error) {
	l, err := home.New()
	if err != nil {
		return nil, err
	}
	if s.engine == nil {
		src := os.Getenv("GTR_DEVHOST")
		if src == "" {
			src = devhost.DefaultEngineSource
		}
		e, err := devhost.EnsureEngine(ctx, l.Root, src, func(ctx context.Context, dir string) error {
			self, err := selfExecutable()
			if err != nil {
				return err
			}
			s.logf("installing the interpreter (%s, once)…", src)
			cmd := exec.CommandContext(ctx, self, "install")
			cmd.Dir = dir
			var out tailBuffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("%v\n%s", err, out.String())
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		s.engine = e
	}
	work := goenv.FindWork(s.p.Dir)
	goEnv := goenv.Env(os.Environ(), work)
	proj := devhost.Project{Dir: s.p.Dir, Work: work, Tags: s.c.Tags, Cgo: s.c.Cgo, GoEnv: goEnv}
	if work == "" {
		proj.Module = nearestModDir(s.p.Dir)
	}
	if v, err := goOutput(s.p.Dir, "env", "GOVERSION"); err == nil {
		proj.GoVer = v
	}
	if data, err := os.ReadFile(filepath.Join(s.root, lock.FileName)); err == nil {
		sum := sha256.Sum256(data)
		proj.LockSum = hex.EncodeToString(sum[:])
	}
	pkgs, err := devhost.List(ctx, s.p.Dir, append(withoutKey(goEnv, "PWD"), "PWD="+s.p.Dir), s.c.Tags, s.entry)
	if err != nil {
		return nil, err
	}
	devhost.MarkGeneric(pkgs)
	main, mainMod := "", ""
	for _, p := range pkgs {
		if p.Name == "main" && (main == "" || p.Dir == filepath.Join(s.p.Dir, filepath.FromSlash(strings.TrimPrefix(s.entry, "./")))) {
			main = p.ImportPath
			if p.Module != nil {
				mainMod = p.Module.Path
			}
		}
	}
	if main == "" {
		return nil, errors.New("no main package at " + s.entry)
	}
	own := s.own
	// Hot: the module being developed and what was edited lately; the rest
	// of the project is compiled into the host until it is edited.
	isHot := func(p devhost.Package) bool {
		return hot[p.ImportPath] || p.Module != nil && p.Module.Path == mainMod
	}
	plan := devhost.NewPlan(pkgs, main, func(m devhost.Module) bool { return m.Main || own[m.Path] }, isHot,
		devhost.Rules{Interpret: s.dc.Interpret, Compile: s.dc.Compile})
	if plan.Reason != "" {
		return nil, errors.New(plan.Reason)
	}
	dirOf := map[string]string{}
	ownPkg := map[string]bool{}
	for _, p := range pkgs {
		dirOf[p.ImportPath] = p.Dir
		ownPkg[p.ImportPath] = p.Module != nil && (p.Module.Main || own[p.Module.Path])
	}
	key := devhost.Key(s.engine, proj, plan, func(ip string) string {
		if !ownPkg[ip] {
			return ""
		}
		return dirStamp(dirOf[ip])
	})
	if h, ok := devhost.Cached(l.Root, key, plan); ok {
		h.Pkgs = pkgs
		return h, nil
	}
	s.logf("building the interpreter host for %d compiled packages (the first time takes a minute or two)…", len(plan.Boundary))
	start := time.Now()
	h, err := devhost.Build(ctx, l.Root, key, s.engine, proj, plan, nil)
	if err != nil {
		return nil, fmt.Errorf("%v (log: %s)", err, filepath.Join(devhost.HostDir(l.Root, key), "build.log"))
	}
	s.logf("host built in %s (%d packages from source, %d compiled)", time.Since(start).Round(100*time.Millisecond), len(plan.Interpreted), len(plan.Compiled))
	h.Pkgs = pkgs
	return h, nil
}

// selfExecutable is gtr-manager itself, which installs the engine (a test
// points it at a built gtr-manager).
var selfExecutable = os.Executable

func nearestModDir(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return dir
		}
	}
}

// dirStamp summarizes the files of a package directory (names, sizes,
// times) for the host key of a compiled own package.
func dirStamp(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	h := sha256.New()
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			fmt.Fprintf(h, "%s %d %d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// tailBuffer keeps the last 64 KiB written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailMax = 64 << 10

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailMax {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-tailMax:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}
