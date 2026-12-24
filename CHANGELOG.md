# Changelog

## Unreleased

### Fixed
- `TestVersionAndPublish` failed on a machine with `gtr login`: it now runs with its own gtr
  home, so `gtr publish` takes git as in CI.

## 0.2.1 — 2026-12-24

The release of 0.2.0 (and of 0.1.8 before it) stopped at its tests; 0.2.1 is 0.2.0 with them passing.

### Fixed
- `TestNewTemplates` expected the orm-driver template's dev dependency as `github:shibisty/orm.go`;
  the template takes `orm` from the registry (`^0.2`) since 0.1.8.
- gofmt in `devproxy_test.go`.

## 0.2.0 — 2026-12-24 (not released)

### Added
- `gtr dev` starts changes in an interpreter (ADR-0013). `--mode tiered` (the default):
  - A change runs from source at once, about half a second in the spike. `go build` runs in
    the background and the native build takes over when it is ready.
  - The module being developed, the packages edited lately (kept in `~/.gtr/dev/hot`, for
    14 days) and the project's generic packages run from source, with everything that
    imports them.
  - The rest of the project and every dependency are compiled into a host program,
    `~/.gtr/dev/hosts/<key>`. It is built on the `gtr-devhost` engine (ixgo), which is
    installed into `~/.gtr/dev/engine` (`GTR_DEVHOST` picks another source). The host is
    rebuilt only when the compiled part changes; until then `go build` serves.
  - Editing a compiled package of the project moves it to the interpreted side.
  - `--mode interp` uses the interpreter only, `--mode native` builds and restarts (the old
    behaviour).
- `gtr dev` holds the address of a program that imports `net/http` (`HTTP_ADDR`, or
  `dev.addrEnv`), and every instance gets a port of its own:
  - Changes are looked for before a request is served, so a refresh right after a save
    waits for the new version instead of getting the old one or *connection refused*.
  - Broken code, or a program that exits, gets an HTML error page (JSON for
    `Accept: application/json`) with `file:line` links. The page reloads itself when the
    next version is ready.
  - `X-Gtr-Dev-Tier: interp|native` says which tier answered.
  - Instances are swapped once the new one listens (`dev.swap: "stop-first"` to stop the
    old one first) and stopped gracefully. On Windows that is `CTRL_BREAK_EVENT` to the
    instance's process group, where `gtr dev` used to kill it.
- The `dev` block of `gtr.json`: `mode`, `addr`, `addrEnv`, `proxy`, `swap`, `wait`,
  `stopTimeout`, `interpret`, `compile`.
- When the interpreter cannot load a change (it rejects some valid code: generics it cannot
  export, assembly) while `go build` of it runs, requests wait for `go build`'s verdict
  instead of getting the interpreter's error page. `--mode interp` shows the page.
- A page's styles, scripts, images and fonts (`Sec-Fetch-Dest`) reuse a snapshot of the
  watched files younger than 300 ms; navigations, `fetch()` / API calls and clients without
  `Sec-Fetch-Dest` are checked every time.
- Windows: the instances are in a job object and end with `gtr dev`, even when it is
  killed; the host's `go.work` lists its uses relative to its directory.

## 0.1.8 — 2026-11-19

### Changed
- The fullstack template (`gtr new --template fullstack`) takes its packages from the registry
  under their scoped names: `@fullstack/validation`, `@fullstack/passport`, `@fullstack/orm`,
  `@fullstack/testing`, `@orm/sqlite`, `@migration/orm`, `@passport/local`.

## 0.1.7 — 2026-11-19

### Added
- A progress line for `gtr install` (and `add`, `update`, `ci`, `sync`) in a terminal: the phase
  (resolving, installing, Go modules, linking, writing go.mod), a bar or a counter and the
  package at hand, with the log lines above it; the summary says how long it took. Without a
  terminal (CI, pipes, `gtr mcp`) one line per phase. `GTR_PROGRESS=0` turns the line off,
  `GTR_PROGRESS=1` forces it.

### Fixed
- A go.mod gtr generated for a workspace member that was renamed since is replaced, not
  refused, when another project uses the member through `file:`.

## 0.1.6 — 2026-11-19

### Added
- Scoped package names (ADR-0012): `@orm/postgres`, imported as `orm/postgres` (go.mod and
  go.work have the import path, gtr.json the name). Linked at `gtr_modules/@orm/postgres`,
  stored as `@orm+postgres@<version>-<hash8>`; `gtr add @orm/postgres[@range]`,
  `gtr yank @orm/postgres@0.1.0`; `gtr build` names a scoped program after its last part.
- `gtr publish -r`: publishes every workspace member that is not private and whose version
  the registry does not have yet, dependencies first, skipping published ones. Each
  repository it publishes from must be clean: the monorepo, or every member's own (members
  as git submodules of the workspace).

### Changed
- The default registry is the public `https://gtr.shibisty.com` (was `http://localhost:4873`;
  a local one is `GTR_REGISTRY=http://localhost:4873` or `gtr login --registry …`).
- Publishing to the registry from a workspace turns `workspace:` ranges and `file:` paths to
  members into registry ranges in the archive's gtr.json (`workspace:^` → `^1.2.3`, as pnpm);
  the member's own gtr.json is not changed. Paths outside the workspace and private members
  are refused.
- The gtr registry: `"greet": "^0.1"` (or `gtr add greet`) installs from it: versions and their
  gtr.json from the package index, archives checked against their SHA-256, `registry:<url>` and
  the checksum in gtr.lock, yanked versions skipped unless locked, `--offline` from the store.
  `gtr login` (email and password, or `--token`; `~/.gtr/registry.json`, apart from the launcher's `config.json`), `logout`, `whoami`,
  `search`, `info`, `yank [--undo]`/`unyank`, `owner [add|remove]`. `GTR_REGISTRY` (default
  `http://localhost:4873`) and `GTR_REGISTRY_TOKEN`.
- `gtr publish` uploads to the registry when logged in (`--registry <url>`): the files git does
  not ignore, without generated and build files, as a `.tar.gz` (`--dry-run` lists them,
  `--allow-dirty`); `--git` keeps pushing the version tag.
- `gtr run`, `gtr build`, `gtr test` and `gtr dev` warn when the package is not in `go.work`
  (a workspace member added since the last `gtr install`) instead of leaving only go's
  "directory prefix . does not contain modules listed in go.work".
- They also say `run gtr install` when a package has neither a go.mod nor a go.work yet,
  before go fails with "go.mod file not found".
- `gtr version <current version>` makes the first release of a package whose version was
  never tagged (it started at 0.1.0): the CHANGELOG "## Unreleased" becomes that version and
  the commit is tagged, instead of "version 0.1.0 is not higher than the current 0.1.0".
- `gtr new --template fullstack`: a web application on the fullstack framework (SQLite, users,
  login and registration, migrations, seeders, views, HTTP tests). Template files without the
  `.tmpl` suffix are copied as they are (HTML views keep their `{{...}}`); `__dot__` in a template
  file name becomes `.` (`.env.example`, `.gitignore`).

- `gtr run <name>` without such a script runs the gtr command of that name for `test`, `build`,
  `dev`, `install` and `ci` (`gtr run test` → `gtr test`), with a note, instead of an error.
- A script can be run by its name alone (`gtr migrate` → `gtr run migrate`) when it is not a gtr
  command; mistyped commands and scripts get a "did you mean" suggestion.

- npm packages for the frontend: `"preact": "npm:^10.19"` in gtr.json (or `gtr add npm:preact`)
  installs from registry.npmjs.org (`GTR_NPM_REGISTRY`, `GTR_NPM_TOKEN`) into `node_modules/`, without
  npm: npm range rules, npm-style hoisting with nested versions, integrity checks, a store in
  `~/.gtr/store/npm`, the `npm` section of gtr.lock (`gtr ci` installs it exactly; `--offline` works
  from the store). Install scripts never run. gtr packages may declare `npm:` dependencies.

### Fixed
- `gtr publish` sets the branch upstream on the first push, so a later plain `git push`
  no longer fails with "The current branch master has no upstream branch".

## 0.1.4 — 2026-11-08

(0.1.3 was tagged on the same changes.)

### Added
- `gtr build`: the `build` block of gtr.json (entry, output, ldflags with `{{version}}`,
  `{{commit}}`, `{{date}}`, `{{name}}`, tags, cgo, trimpath, targets, files) into
  `build/<version>/<os>-<arch>/`; `--all-targets` in parallel; `--archive` writes the
  release archives and `SHA256SUMS` (ADR-0008, ADR-0010).
- `gtr dev`: build, run with `.env`, rebuild and restart on changes.
- `gtr test`: `go test ./...` with `--unit`/`--integration`/`--e2e` build tags,
  `--coverage` with the `test.coverage` threshold and `--html`, `--watch`, `-r`.
- `gtr version <patch|minor|major|prerelease|x.y.z>`: bump gtr.json, date CHANGELOG.md,
  commit and tag (`v1.2.3`, or `<name>@1.2.3` in a subdirectory of the repository).
- `gtr publish`: checks (name, version, not private, no `file:`/`workspace:` dependencies,
  clean repository, tag on HEAD, tests, tag not on the remote yet), then pushes branch and tag.
- `gtr link` / `gtr unlink`: use a local copy of a package without changing gtr.json or
  gtr.lock (`.gtr/links.json`); `gtr ci` refuses links.
- `gtr init --ci`: a GitHub Actions workflow running `gtr ci` and `gtr test --coverage`.
- gtr.json for gtr-manager itself: releases are built with `gtr-manager build --all-targets --archive`.

### Removed
- `build.sh`, `build.ps1`, `win.ps1`, `release.sh`: `gtr build` and `make build|all|release` replace them.

### Changed
- A workspace root without Go code of its own is no longer a module: no `go.mod`, not in
  the `use` of `go.work` (gopls reported its dependencies as "not used in this module").
  A root `go.mod` generated earlier is removed by the next `gtr install` (ADR-0009).

## 0.1.2 — 2026-11-08

### Fixed
- `v0.0.0-…` pseudo-versions of `gopkg.in/….v1` modules are accepted, as the go command
  does (`gopkg.in/yaml.v3` requires `gopkg.in/check.v1 v0.0.0-20161208181325-20d25e280405`).

## 0.1.1 — 2026-11-08

### Added
- `gtr list [--tree | --depth N] [--json]`, `gtr why <name>` (from `gtr.lock`, no network)
  and `gtr outdated [--all] [--json]` (wanted / latest per package).
- `gtr run`: `pre<name>` and `post<name>` hooks; variables from `.env` and `.env.local`
  (the workspace root's first in a member; the environment wins; `--no-env` skips them);
  scripts run in the directory of the nearest `gtr.json`.
- Sources `gitlab:group/project[//subdir]#range` (GitLab REST API, `GTR_GITLAB_URL`,
  `GTR_GITLAB_TOKEN`) and `git+https://…`, `git+ssh://…`, `git+file://…` (through the
  `git` command, shallow fetches cached in `~/.gtr/cache/git`).
- Packages and modules are downloaded in parallel (8 at a time).
- `--offline` for install, add, update, ci, sync and remove (or `GTR_OFFLINE=1`): only
  the store and the module cache are used.
- `gtr new --template <t>` (`-t`): `app` (default), `cli`, `lib`, `orm-driver`, `none`.
- Fuzz tests of the semver parser; end-to-end tests that run the built gtr-manager on the
  projects in `cmd/gtr-manager/testdata/projects`.

## 0.1.0 — 2026-10-09

### Added (stage 4, workspaces — ADR-0009)
- `"workspaces": ["core", "drivers/*", "!drivers/old"]` in a root `gtr.json`. Members are
  used in place instead of any other source of their name (ranges still checked), so a
  member's committed `gtr.json` keeps its real source; `workspace:*` / `workspace:<range>`
  name a member explicitly (`gtr add <member>`).
- One resolution for the whole workspace from the root (members' `devDependencies`
  included): one `gtr.lock` and `gtr_modules/` at the root; generated `go.mod` in the root
  and every member, and `go.work` at the root (`use` + `replace`); hand-written or edited
  files are refused unless `gtr sync --force`. A `go.work` left from a former workspace is
  removed.
- Commands in a member act on the workspace; `gtr add`/`remove` change the member's
  `gtr.json` (saved only after a successful install). `gtr run -r <script>` runs a script
  in every member that defines it, dependencies first. Scripts get `GOWORK=<root>/go.work`
  instead of `GOWORK=off` and no `-mod=mod`.
- A member's generated `go.mod` lists only what the member needs (not the whole workspace
  build list), and a member used as a `file:` package by another workspace keeps it, so
  sibling families can share packages (`"orm": "file:../orm.go/core"`).

### Fixed
- A GitHub token that cannot see a repository (the default `GITHUB_TOKEN` of a GitHub
  Actions run belongs to its own repository) no longer hides public repositories: on 404
  gtr asks again without the token. When the repository is private, the error says the
  token needs access (`GITHUB_TOKEN: ${{ secrets.GTR_TOKEN }}`).
- `gtr run -r` in a workspace reached through a symlink (macOS temp and home paths under
  `/var` → `/private/var`): the script gets `PWD` set to the member directory, so the go
  command sees it under the same path as `go.work` ("directory prefix . does not contain
  modules listed in go.work").
- An untagged repository (`0.0.0-g<sha>`) satisfies peer ranges during resolution too,
  as the final peer check already allowed: a strategy with peer `passport ^0.1` installs
  before passport is tagged.

### Added (stage 3, step 3)
- **`gtr sync`** carries manual `go.mod` edits over to `gtr.json` — new and removed
  `require`s of modules, versions outside the current range, `replace <package> => ../dir`
  as a `file:` source, an indirect module raised above what gtr selects (it becomes a
  dependency), a go directive above the generated one (`engines.go`) — and imports a
  `go.mod` gtr did not write (existing Go projects), keeping its module versions. Edits it
  cannot carry (a gtr package without a source, a module replaced by a directory or by
  another module, a gtr package version changed in `go.mod`, a renamed module, `tool`,
  `exclude`, `godebug` and `ignore` directives, an `engines.go` with an upper bound) are
  listed, and nothing is changed. `gtr.json` is now saved before `go.mod` is written.
  `gtr sync --force` still discards edits.
- **go environment**: in a project with a generated `go.mod`, `gtr run` scripts get
  `GOPROXY=off`, `GOWORK=off` and `-mod=mod` (unless `GOFLAGS` sets `-mod`; `GOFLAGS`
  from `go env -w` is kept). `gtr run` survives Ctrl+C until the script exits, and does
  not wait for background processes that keep its output open.
- **gtr hints after go errors** (`package X is not in std`, `missing dot in first path
  element`, `no required module provides package`, `module lookup disabled by
  GOPROXY=off`, `ambiguous import`, `updates to go.mod needed`) in `gtr run` output, unless
  stderr is a terminal.
- Package names taken by the Go standard library (`go list std` of the active Go, cached
  per Go version) are rejected by `gtr init` and `gtr install`.
- `gtr init` in a directory with a `go.mod` offers its module path as the name and points
  to `gtr sync`.

### Added (stage 3, step 2)
- **External Go modules** keyed by module path (`"github.com/go-sql-driver/mysql": "^1.8"`),
  in the project and in gtr packages: GOPROXY protocol (`GTR_GOPROXY`, `GOPROXY`,
  `GTR_GOPROXY_PRIVATE` for `GOPRIVATE`/`GONOPROXY` modules), versions by range like
  `go get` (retractions, `+incompatible` last), then minimal version selection to the same
  build list as the go command; `go.mod` and zip hashes pinned in `gtr.lock` (`integrity`,
  `goMod`) and checked against the checksum database (`GTR_GOSUMDB`, `GOSUMDB`,
  `GONOSUMDB`, `GOPRIVATE`); `.mod` files cached for offline reinstalls and re-checked on
  every use; modules stored in `~/.gtr/store/go` and linked into `gtr_modules/.go/`.
- The project `go` directive uses Go's version ordering (`1.22` < `1.22.0`), so modules
  with a full `go 1.22.0` line no longer make the go command rewrite go.mod.
- `gtr add github.com/x/y[@range]`; the project `go` directive also covers the modules'
  `go` lines.

### Added (stage 3, step 1)
- **New `gtr.json` format (ADR-0003):** the key is the import path, the value the source —
  `"orm": "github:shibisty/orm.go#^0.1"`, `"orm-mysql": "github:shibisty/orm.go/drivers/mysql"`,
  `"passport": "file:../passport.go"`. Old files are migrated on the next install
  (`"github:owner/repo"` keys, `engine`, `website`, `entrypoint`), with warnings.
- **Resolver (ADR-0004):** versions from git tags (monorepo prefixes `<name>@x.y.z`,
  `<subdir>/vx.y.z`), npm-style ranges, one version per package, backtracking with a
  conflict report, locked versions preferred, `peerDependencies` checked, the package name
  must match the key.
- **`gtr.lock`** with version, source, commit and `h1:` integrity (the go.sum algorithm).
  A locked tag that now points at another commit stops the install until
  `gtr update <name>`; an untagged dependency stays on its locked commit; `gtr ci`
  re-hashes stored packages and fails if one was modified through `gtr_modules/`.
- **Store (ADR-0005):** packages are stored once in `~/.gtr/store/gtr/<name>@<version>-<hash>`,
  immutable, with a generated `go.mod`.
- **`gtr_modules/`** links (junctions on Windows, copies as a fallback) and a generated,
  canonical `go.mod` with a content hash; manual edits are detected, go's own bookkeeping
  (`// indirect` moves, `toolchain` lines) is not (ADR-0001). Entries in `gtr_modules/`
  that gtr did not create are left alone.
- Commands: `install` (without arguments: everything), `add [-D]`, `remove`, `update [name]`,
  `ci`, `sync --force`.
- `init` writes a schema-valid `gtr.json` (`engines.go`, `homepage`), validates the package
  name and adds generated files to `.gitignore`.

### Changed
- `install <source>` is `add <source>`; packages go to `gtr_modules/` instead of `packages/`.
- Untagged repositories are installed from the default branch only for the range `*`.

### Added (stage 2)
- `release.sh` and `release.workflow.yml`: release archives and `SHA256SUMS` in the
  format `gtr` installs from (ADR-0008).
- `GTR_GITHUB_API` (+ `GTR_GITHUB_TOKEN`) — GitHub Enterprise or a mirror for package
  downloads; `GITHUB_TOKEN` is never sent to it.

### Fixed
- `uninstall` never found packages: dependencies were saved as `github:owner/repo`
  but looked up as `owner/repo`. The same mismatch let `install` add a duplicate.
- `install` wrote `gtr.json` before downloading: a failed download left a package
  "installed". Now `gtr.json` changes only after a successful download.
- `install` of GitLab, Bitbucket, git URLs and registry packages silently wrote them
  to `gtr.json` without downloading; now it is an error.
- Saving `gtr.json` dropped every field GTR does not know (`description`, `license`,
  …). Unknown fields are kept; the file is written atomically.
- Package names are validated: `github:../../x` could make `uninstall` delete a
  folder outside the project; archives with `../` paths (zip-slip) are rejected.
- `@1.2.0` was ignored and the default branch was always installed; now the tag
  `v1.2.0` (or `1.2.0`) is used. Ranges fail with a clear message.
- GitHub errors: HTTP status is checked, 404 suggests `GITHUB_TOKEN` for private
  repositories, rate limits and invalid tokens are reported as such; requests time out.
- The download cache lived next to the executable (not writable in Program Files);
  it is now `~/.gtr/cache/downloads` (`GTR_HOME`, ADR-0005).
- `run` with a missing script exited with 0; now it is an error listing the scripts.
  The exit code of a failed script is returned as the exit code of `gtr-manager`.
- `new` removes the folder it created if initialization fails.
- `Makefile` used spaces instead of tabs; `build.ps1`/`win.ps1` left `GOOS`/`GOARCH`
  set in the console and ignored `go build` failures; `build.sh` used a different
  output layout than `build.ps1`.

### Added
- `init -y` / `new <name> -y` — accept defaults without questions.
- `run <script> -- args…` — extra arguments for the script.
- `GITHUB_TOKEN` support.
- Tests for all packages; CI workflow (`ci.workflow.yml`, move it to `.github/workflows/`).

### Changed
- Default scripts: `build` is `go build ./...` (was `go build`).
