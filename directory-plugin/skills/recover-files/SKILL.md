---
name: recover-files
description: Snapshot files before a risky change and recover files that were deleted, overwritten or moved by mistake, using the oops command. Use before deleting, moving or bulk-editing a user's files outside a git repository, and whenever the user says a file is missing or asks to undo changes to files.
---

# Recovering files with oops

`oops` is a free command-line program that snapshots folders and puts them back.
It prints JSON when you run it. If `ok` is false, read `message` and follow `hint`.

## First, check that it is installed

```
oops version
```

If the command is not found, tell the user that nothing can be snapshotted or
recovered with oops yet, and point them to https://github.com/dev-adalz/oops for
instructions. Let them install it themselves.

## Before a risky change

Snapshot the narrowest folder or file that covers the change:

```
oops save "/full/path" -m "what is about to happen"
```

Stop and ask the user if this fails, or if the reply lists `not_protected` paths
that the change would touch. After the change, run `oops diff "/full/path"` and
check that only the intended files changed.

## When something went wrong

1. Stop changing files and tell the user what happened.
2. Find what was lost with `oops diff "/full/path"`, or `oops find "part-of-name"`
   if the location is unknown.
3. Preview the fix, using the narrowest path that covers the damage:

   ```
   oops undo "/full/path" --dry-run
   ```

4. Undo reverts every change under that path since the snapshot, including the
   user's own edits. If the preview lists anything unexpected, ask first.
5. Run the same command without `--dry-run`. Add `--keep-new` to keep files made
   since the snapshot, or `--id ID` to use a snapshot that `oops find` reported.
6. Confirm with `oops diff` and tell the user what came back. `oops redo` reverses
   an undo.

## Limits to be honest about

- Only files that were snapshotted beforehand can be recovered.
- This plugin does not take snapshots automatically. If the user wants that, tell
  them about `oops setup claude`, which changes their Claude Code settings, and
  let them decide whether to run it. `oops setup claude --dry-run` previews the
  change and `oops setup claude --remove` takes it out again.
- Do not install `oops` or change the user's Claude settings unless they ask.
- Snapshots stay on the same computer, so they are not a backup.
- Do not run `oops clean` or `oops protect --remove` unless the user asks.
