# oops

**Instant undo for anything an AI agent does to your files.**

AI agents now tidy desktops, rename photos and edit documents. Sometimes they
delete the wrong thing, and `rm` has no recycle bin. `oops` remembers how a
folder looked and puts it back, whichever agent or command made the mess.

```
$ oops save ~/Documents
$ # ...the agent does something terrible...
$ oops diff ~/Documents
3 changes since 244da753 (- deleted, ~ modified, + added, > moved):
  - "Family Photos/2011/beach.jpg"
  - "Family Photos/2011/cake.jpg"
  ~ "Taxes/return.txt"
$ oops undo ~/Documents/"Family Photos"
Reverted 2 changes, back to 244da753. `oops redo` reverses this.
```

## Made for agents

- **Built-in MCP server** (`oops mcp`) with save, diff, undo, redo and list.
- **Short JSON output** whenever it is not talking to a terminal. Thousands of
  changes become counts, folders and a few examples, so they don't flood the context.
- **Errors say what to do next**, with stable codes and exit statuses.
- **Safe to repeat.** Saving an unchanged folder returns the existing snapshot.
- **Undo is undoable.** The current state is saved before anything is reverted.
- **Automatic mode.** A Claude Code hook can save before every risky step.

`oops setup` prints how to connect it. `oops guide` prints instructions for any
other agent. Neither changes anything.

## Speed

50,000 files (487 MB), 24-core machine, WSL2, files already in memory cache:

| | |
|---|---|
| First save | 659 ms |
| Save again, nothing changed | 49 ms |
| See what changed | 47 ms |
| Restore the whole deleted folder | 767 ms |

Run `./bench.sh` for your own numbers.

## Build

Linux, Go 1.27 or newer, no other dependencies:

```
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o oops .
go test ./...
```

## Know the limits

- **It is not a backup.** Snapshots live on the same computer, in
  `~/.local/share/oops` (change with `OOPS_HOME`). A dead disk, or an agent that
  deletes that folder, takes them too.
- Only folders you saved are protected, only as of the last save.
- Undo reverts everything under the path since the save, your own edits
  included. Use a narrow path, `--dry-run` or `--keep-new`.
- Snapshots are unencrypted copies readable only by your user account. Sensitive
  files stay in them until `oops clean` drops them.
- The first save copies everything, so it needs that much free space. Later
  saves store only changed files.
- Owner, extended attributes and hard links are not restored. Files it cannot
  read are listed as `not_protected`.
- It undoes files only: not emails, databases on servers, or anything online.
