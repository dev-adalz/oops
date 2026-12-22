---
name: undo
description: Recover files that were deleted, overwritten or moved by mistake, or revert what the agent did. Use when the user says a file is missing, asks to undo or roll back changes to files, or when you notice you changed something you should not have. Also use before a risky bulk change to files outside a git repository.
---

# Undoing file changes with oops

The oops tools can bring files back, including after shell commands such as `rm -rf`.
Snapshots are taken around each of your steps automatically.

## Something went wrong

1. Stop making changes and tell the user what happened.
2. Look before acting: call `diff` on the affected folder, or `find` with part of
   the file's name if you do not know where it was.
3. Call `undo` with `dry_run` set to true and the narrowest path that covers the
   damage. Check that the list contains only what should be reverted.
4. Run the same `undo` without `dry_run`.
   - To revert only your own changes and keep the user's edits, set `agent_only`.
   - To bring back files without removing newer ones, set `keep_new`.
   - To restore an older version, pass the `id` that `find` or `list` returned.
5. Confirm with `diff`, then report what came back. Mention anything listed under
   `failed`, `kept_yours` or `not_protected`.

`undo` can be reversed with `redo`.

## Before a risky bulk change

Call `save` on the folder first, with a short note. Automatic snapshots cover the
working folder, protected folders and paths named in a command, but not files a
script changes elsewhere.

## Limits

- Snapshots stay on this computer. They are not a backup.
- Never run `oops clean` or `oops protect --remove` unless the user asks.
