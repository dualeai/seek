# seek-router

The `seek-router` plugin gives Claude Code and Codex agents ranked Seek results
in place of every matching line. It has two parts:

- The `seek-search` skill, which teaches the agent the Seek query syntax.
- A hook, which routes simple shell searches to Seek. It leaves the built-in
  `Grep` and `Glob` tools unchanged.

The plugin needs `seek` on `PATH`, `jq`, and a POSIX `awk`; without them, the
hook routes nothing. See [Agent integration](../../README.md#agent-integration)
to install it.

## What the hook does

```text
grep -rni Foo ./cmd
  -> seek -n 20 -m 3 'case:no content:"Foo"' './cmd'

rg -l 'class Router|route_request' ./src | head
  -> seek -n 10 -m 3 'case:yes type:file content:"class Router|route_request"' './src'
```

Routed searches show the most relevant matches, not every match: at most 20
files and 3 matches per file. On the first routed search of a large repository
or folder, Seek builds its indexes, which can take tens of seconds.

To get every match, prefix the command with `SEEK_ROUTER=off`. To stop all
routing, set `SEEK_ROUTER=off` in the environment that starts the agent.

The hook never blocks a command. It approves each search that it routes. For
any other command, or on any error, Claude Code or Codex runs the original
command.

### Supported commands

The hook routes one command made of literal words and quoted strings. A
command that prints only file names can also pipe to `head`, with an optional
positive line count.

- `grep`: a recursive search with an explicit path and the `r`, `n`, `l`, `H`,
  `I`, `F`, `E`, or `i` flags. The pattern is one word, or any string with `F`.
- `rg`: one pattern (or `-e` pattern), optional literal paths, and the `i`,
  `F`, `l`, `n`, `H`, `I`, `A`, or `C` flags or their long forms. A context
  flag needs an explicit path.
- `git grep`: one pattern, the `n`, `l`, `F`, or `i` flags, and literal paths
  after `--`. The pattern has no regular-expression operator, or is any string
  with `F`.
- `fd`: `fd [-t f] NAME [ROOT...]`, where `NAME` is a literal name with no `/`
  and no regular-expression operator. An uppercase ASCII letter in `NAME`
  makes the search case-sensitive.
- `find`: `find ROOT... -type f -name PATTERN`, or with `-name PATTERN` first,
  and an optional final `-print`. `PATTERN` can hold `*`.

`-i` becomes `case:no`; other content searches use `case:yes`. Regular
expressions follow Seek's [query syntax](../../README.md#usage). With no path,
Seek searches the current folder, as the original command does.

## Contributing

The hook contract: `bin/router.sh` reads the hook payload and always exits
with status 0. It writes `allow` with `updatedInput` (only `command` changes),
or nothing. The plugin calls only the public `seek` command.

```text
.claude-plugin/plugin.json   Claude Code manifest
.codex-plugin/plugin.json    Codex manifest
hooks/hooks.json             shared PreToolUse hook (5-second timeout)
bin/router.sh                fail-open wrapper
lib/router.awk               shell parser and command adapters
skills/seek-search/SKILL.md  Seek query guide
test/                        wrapper, adapter, and package tests
```

The plugin uses only the two manifests above, with no root `plugin.json`.

Run `make test-plugin` from the repository root. It builds Seek and tests every
adapter, the fail-open paths, the manifests, and the hook timeout. To try a
checkout, put `seek` on `PATH` and start Claude Code with
`claude --plugin-dir ./plugins/seek-router`. In this repository, Codex runs
`.codex/hooks.json` after you trust it in `/hooks`.
