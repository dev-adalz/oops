# Contributing to Oops

Thanks for looking. You don't need to write Go to help.

## Without code

- Run `oops demo` and tell us what confused you.
- Report a bug: what you ran, what you expected, what happened, your system and
  `oops version`.
- Have a question or a rough idea? Use
  [Discussions](https://github.com/dev-adalz/oops/discussions).

For security problems, follow [SECURITY.md](SECURITY.md).

## Build and test

You need Go 1.27 or newer, nothing else.

```sh
git clone https://github.com/dev-adalz/oops
cd oops
CGO_ENABLED=0 go build -o oops .
gofmt -l .        # should print nothing
go vet ./...
go test ./...
```

The tests use a temporary store, so they don't touch your real snapshots. When
you try your own build by hand, give it a store of its own too:

```sh
OOPS_HOME=$(mktemp -d) ./oops demo
```

## Where things are

The code is in `internal/oops`. The `main.go` at the top only starts it, and
`scripts` has the benchmark and the release build.

| File | What it does |
| --- | --- |
| `cli.go` | commands and output |
| `scan.go` | reads a folder and finds what changed |
| `store.go`, `parts.go` | saves snapshots and the parts of big files |
| `core.go` | save, diff, undo and restoring files |
| `hook.go`, `setup.go`, `session.go` | Claude Code hooks and what each step did |
| `setup_pi.go`, `pi.ts` | the pi extension, which passes pi's steps to `oops hook` |
| `agent.go` | the MCP server |
| `ui.go`, `ui.html` | the timeline |
| `platform_*.go`, `vault_*.go` | the parts that differ per system |

## Pull requests

- For anything bigger than a small fix, comment on the issue first so nobody
  does the work twice.
- One change per pull request. Say what it fixes and how you checked it.
- Add a test when behaviour changes. CI runs them on Linux, macOS and Windows.
- No new dependencies. Oops uses the standard library only.
- Snapshots people already have must stay readable.
- If a change could lose or skip a file, say so. That matters more than speed.

Using AI to write code is fine, this project does too. Read it, run it, and be
able to explain it before you send it.

Your contribution will be under the [MIT license](LICENSE).
