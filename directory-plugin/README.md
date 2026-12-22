# Oops File Recovery

Teaches Claude to take a snapshot before it deletes, moves or bulk-edits your
files, and to bring files back when something goes wrong. Try asking "snapshot
this folder, then tidy it up" or "bring back the photos you just deleted".

## What you need

This plugin contains only instructions for Claude. They use `oops`, a free, open
source program for macOS, Linux and Windows that you install yourself:
[installation instructions](https://github.com/dev-adalz/oops#install).

It works in Claude Code, where Claude can run commands on your computer.

## What it does

- Before a risky change, Claude runs `oops save` on the folder.
- If files go missing, Claude finds them, previews the fix, then restores them.
- Everything stays on your computer. Nothing is uploaded, and there is no account.

## Limits

- Only files that were snapshotted beforehand can be recovered.
- Claude decides when to take a snapshot. For automatic snapshots around every
  step, see `oops setup claude` in the
  [project documentation](https://github.com/dev-adalz/oops).
- Snapshots are unencrypted copies on the same computer. They are not a backup.
