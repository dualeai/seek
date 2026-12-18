# seek

[![CI](https://github.com/dualeai/seek/actions/workflows/ci.yml/badge.svg)](https://github.com/dualeai/seek/actions/workflows/ci.yml)
[![CodSpeed](https://img.shields.io/endpoint?url=https://codspeed.io/badge.json)](https://codspeed.io/dualeai/seek?utm_source=badge)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue)](LICENSE)

Seek is ranked local code search for AI coding agents. Where grep and ripgrep
print every matching line, Seek shows the most relevant files first, with
context. `seek 'sym:Name'` finds definitions. A query also uses a bundled local
model to find and rank code by meaning, so a plain description works too. In
Git repositories, Seek follows Git's ignore rules and includes local changes. A
search needs no server, API key, or network.

Repeat searches reuse Seek's indexes and run fast, alone or in parallel. For
the shortest search time, Seek uses all CPU cores and as much memory as a
search needs. Its [agent plugin](#agent-integration) routes the simple shell
searches of Claude Code and Codex to Seek.

## Install

```bash
curl -sSfL https://raw.githubusercontent.com/dualeai/seek/main/install.sh | sh
```

Seek runs on macOS 15 or later and on Linux with glibc 2.39 or later, on amd64
and arm64. The script installs the latest release in `~/.local/bin`. Run it
again to update. [GitHub Releases](https://github.com/dualeai/seek/releases)
also has the binaries.

The executable includes the model and its runtime. Seek also needs:

- [Universal Ctags](https://github.com/universal-ctags/ctags) on `PATH` (or set
  `CTAGS_COMMAND`): `brew install universal-ctags` or
  `sudo apt-get install universal-ctags`.
- Git 2.36 or later for Git repositories. A partial clone needs Git 2.45 or
  later, or a 2024 maintenance release that blocks lazy fetches.

Run `seek completion <shell> --help` for shell completion.

## Quick start

```bash
seek 'handleRequest'                  # the current folder
seek 'sym:handleRequest'              # the definition, not the calls
seek 'handleRequest' ./src ./cmd      # selected paths
seek 'handleRequest' ./src/server.go  # one file
seek 'request authentication flow'    # a description: finds code by meaning
seek --lexical-only 'handleRequest'   # text only, no model work
```

`seek 'sym:handleRequest'` prints:

```text
## src/server.go (Go)
12
13 // handleRequest processes incoming HTTP requests.
14 // It validates auth and delegates to the appropriate handler.
15 [func] func handleRequest(w http.ResponseWriter, r *http.Request) {
16     ctx := r.Context()
17     validateAuth(ctx, r)
18     route(w, r.WithContext(ctx))
```

Seek groups results by file, most relevant first, with 3 lines of context on
each side. In `sym:` results, a tag such as `[func]` or `[class]` marks each
definition. `[uncommitted]` marks a file with local changes. Piped output has
no color. Set `NO_COLOR` to disable color, or `CLICOLOR_FORCE` to force it.

On the first search of a large repository or folder, Seek builds its indexes.
This can take tens of seconds and several GiB of memory and [cache](#cache).

## Agent integration

The `seek-router` plugin teaches an agent the query syntax and routes its
simple `grep`, `rg`, `git grep`, `fd`, and `find` commands to Seek. It needs
`seek` on `PATH`, `jq`, and a POSIX `awk`.

```sh
claude plugin marketplace add dualeai/seek     # Claude Code
claude plugin install seek-router@seek --scope user
claude plugin update seek-router@seek          # update

codex plugin marketplace add dualeai/seek      # OpenAI Codex
codex plugin add seek-router@seek
codex plugin marketplace upgrade seek          # update
```

Start a new session after you install or update the plugin. In Codex, also open
`/hooks` and trust `seek-router`. If the agent runs commands in a sandbox, as
Codex does by default, allow Seek to write to its [cache](#cache). To check the
plugin, ask the agent to run `grep -rn WORD .` with one word from your project.
If the output starts with `##` and a file path, the plugin works.

Routed searches show the most relevant matches: at most 20 files and 3 matches
per file. To run a command unchanged, prefix it with `SEEK_ROUTER=off`. The
[plugin guide](plugins/seek-router/README.md) lists the commands and flags that
the plugin routes, and shows how to stop all routing.

Without the plugin, add this to the agent's instructions:

```text
Use `seek` for ranked code navigation. Put filters in one quoted query and
paths after it: seek 'sym:Name file:src -file:test' ./cmd
Use a plain description when the name is unknown.
Use grep for renames, counts, and absence checks.
```

## Usage

```bash
seek [flags] '<query>' [path...]
```

Flags come before the query, and paths after it. Put all filters inside the one
quoted query. With no path, Seek searches the current folder, the same as `.`.
A file path searches only that file.

| Query | Meaning |
|-------|---------|
| `CoreRouter`, `run\(` | Regular expression in file content or file names |
| `sym:CoreRouter` | Definitions of functions, classes, variables, and more |
| `content:"async def"` | Content only |
| `file:api`, `-file:test` | Keep or drop paths that match |
| `lang:python`, `-lang:go` | Keep or drop a language |
| `case:yes FooBar` | Case sensitivity: `yes`, `no`, or `auto` |
| `type:file config` | List matching files, not lines |
| `foo or bar`, `(foo or bar) lang:go` | Either term; parentheses group terms |

Seek accepts the [Zoekt query syntax](https://github.com/sourcegraph/zoekt/blob/0e68f41329d9/doc/query_syntax.md).
`file:` matches the path as printed, which starts with the path you typed
(Seek prints `./src` as `src`).

| Flag | Meaning |
|------|---------|
| `-n 5` | At most 5 files (`--limit`; default: all) |
| `-m 3` | At most 3 matches per file (`--max-matches`; default: all) |
| `-A 5`, `-C 5` | Lines of context after only, or on both sides |
| `--lexical-only` | Text search only; no model work |
| `-v` | Debug logs and full errors |

### What Seek searches

- In a Git repository, Seek follows Git's ignore rules and includes local
  changes. It searches an ignored file or folder only when you give it as a
  path.
- Outside Git, Seek searches a folder as it is on disk. In each Git repository
  inside that folder, it follows Git's ignore rules.
- When a path that you give is a symlink, Seek searches its target. It does
  not follow other symlinks.

Seek has no file-count limit. It searches the content of every file except
files with a NUL byte, larger than about 4 GiB, not on disk, or unreadable.
Seek finds these files by name only. After the results, it prints how many of
them could also match.

## Search by meaning

Use a plain description of three to six words when you know what the code does
but not its name. A shorter description adds few files by meaning, and a longer
one can add none.

```bash
seek 'validate search query syntax'
seek -n 5 'find request parser lang:go -file:_test\.go$'
```

In every searched folder and repository, Seek also adds files whose code has a
similar meaning. The model ranks them with the text matches. Filters and paths
apply to both. A file with every query word stays in the results. Any other
file must pass a score threshold.

If the model fails, Seek returns the text matches, and `-v` shows the reason.
Set `SEEK_PROVIDER=cpu` to run the model only on the CPU, for example to report
a problem.

## Seek or ripgrep

| | ripgrep | Seek |
|---|---|---|
| Repeat searches | Scan every file again | Reuse the indexes |
| Order | No fixed order | Most relevant first |
| Query | Literal text or regular expression | Also a plain description |
| Definitions | None | Found with `sym:` |
| Context | None by default | 3 lines on each side |
| Local changes | Searched, not marked | Searched and marked `[uncommitted]` |

Seek shows the most relevant results, not a complete list. An empty result does
not prove absence. Use grep or ripgrep for every matching line, counts, renames,
absence checks, multiline or PCRE2 patterns, and replacement output. With the
[agent plugin](#agent-integration), prefix the command with `SEEK_ROUTER=off`:

```sh
SEEK_ROUTER=off grep -rn 'PATTERN' .
```

## Cache

Seek stores its indexes in a cache folder: `~/Library/Caches/seek` on macOS,
`${XDG_CACHE_HOME:-$HOME/.cache}/seek` on Linux. It never stores them in the
searched folders. Set `SEEK_CACHE_DIR` to use another folder.

By default, the indexes use at most 10% of the cache volume and leave 5% of it
free. Set `SEEK_CACHE_BUDGET` (for example `20G`) to change this budget. A
search whose indexes would not fit the budget stops before it builds them, with
exit code 2 and a hint. After a search, Seek removes the least recently used
indexes to fit the budget.

At most once per `SEEK_GC_INTERVAL` (default `24h`), a search also deletes the
cache files that this version of Seek does not use. It deletes files only in
its own subfolders. Keep the cache on a local disk: Seek does not clean up a
cache on a network or FUSE filesystem.

```sh
seek gc --dry-run --sort=size   # show the plan, largest indexes first
seek gc --force                 # clean up now
seek gc --all                   # delete every index that no search uses
```

## Parallel use

Searches of an up-to-date index run at the same time. When an index does not
exist yet, the first search builds it, and the others wait for it.

While another search updates an index, or after an update fails, a search uses
the last complete index. It then returns text matches only, which can lack the
newest changes. A failed update also prints a warning.

## Exit codes

| Code | Meaning |
|------|---------|
| 0 | At least one result |
| 1 | No result; for an absence check, use grep |
| 2 | Error: usage, query, setting, cache, or missing Ctags |

When Seek cannot search a folder or repository, it prints a warning and
searches the others.

## Security

A search uses no network and starts no daemon. It writes no repository
configuration and runs no filter, diff, or credential command from a
repository's Git configuration. See the [security policy](SECURITY.md). Each
release has a CycloneDX SBOM and
[build attestations](https://github.com/dualeai/seek/attestations).

## Contributing

Open an issue to discuss a change before a pull request.

```bash
git clone https://github.com/dualeai/seek.git && cd seek
make install  # modules and test tools
make build    # needs Go 1.27 or later and a C compiler (Xcode tools or GCC)
make test     # also needs Universal Ctags, jq, and python3
```

## License

[Apache-2.0](LICENSE). See [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for
the resources in the executable.
