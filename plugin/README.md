# Oops Undo

Undo for files an AI agent deletes or changes, including with shell commands like
`rm -rf`. Ask Claude to "bring back the photos you deleted", or run
`oops undo --agent` yourself to revert the agent and keep your own edits.

## Install

1. Install the `oops` program (macOS, Linux and Windows) by following the
   [instructions](https://github.com/dev-adalz/oops#install). The plugin does not
   download it for you.
2. Install this plugin and restart Claude Code:
   `/plugin install oops-undo --marketplace dev-adalz/oops`

If you ran `oops setup claude` before, run `oops setup claude --remove` so that
snapshots are not taken twice.

## What it runs

Everything runs on your computer. Nothing is sent anywhere, and there is no account.

- **Hooks**: `oops hook` runs before and after Bash, PowerShell, Write, Edit and
  NotebookEdit calls, and MCP tools whose names suggest they change files. It
  copies files that changed in the working folder, your protected folders and any
  path named in the command. Commands that only read are skipped. If a command
  would delete something that could not be backed up, Claude Code asks you first.
- **MCP server**: `oops mcp` gives Claude the tools save, diff, undo, redo, find
  and list.
- **Skill**: tells Claude how to recover files carefully.
- **Startup check**: a short script that warns you if `oops` is missing.

Copies are stored unencrypted in `~/.local/share/oops`, thin out over time, and
aim to stay within about 50 GB. To delete them all, remove that folder.

## Limits

This is not a backup, because the copies stay on the same computer. Files that a
script changes outside the working folder are only covered if you protect their
folder with `oops protect <folder>`.
