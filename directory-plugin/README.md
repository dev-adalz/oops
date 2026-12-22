# Oops File Recovery

Teaches Claude to take a snapshot before it deletes, moves or bulk-edits your
files, and to bring files back when something goes wrong.

## Try asking

- "Snapshot my Desktop folder, then sort the files into folders by type."
- "Bring back the photos you just deleted."
- "I lost a file called budget.xlsx. Can you find it in my snapshots?"

## What you need

This plugin contains only instructions for Claude. They use `oops`, a free, open
source program for macOS, Linux and Windows that you install yourself:
[installation instructions](https://github.com/dev-adalz/oops#install).

It works in Claude Code, where Claude can run commands on your computer.

## What it does

- Before a risky change, Claude runs `oops save` on the folder.
- If files go missing, Claude finds them, previews the fix, then restores them.
- Snapshots stay on your computer, and there is no account. Claude sees the file
  names that `oops` prints, as with any command it runs.

## Limits

- Only files that were snapshotted beforehand can be recovered.
- With the plugin alone, Claude decides when to take a snapshot. For automatic
  snapshots around every step, run `oops setup claude`. It changes your Claude
  Code settings: preview with `--dry-run`, take it out again with `--remove`.
- The plugin does not install anything or change your Claude settings by itself.
  Snapshots do stay on your disk, in the `oops` storage folder.
- Snapshots are unencrypted copies on the same computer. They are not a backup.

## Help

- Something not working? Run `oops version` in a terminal first. If it is not found,
  install `oops` and restart Claude Code.
- [Ask a question or report a problem](https://github.com/dev-adalz/oops/issues)
- [Privacy policy](https://github.com/dev-adalz/oops/blob/main/PRIVACY.md)
