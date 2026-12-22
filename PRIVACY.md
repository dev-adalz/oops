# Privacy policy

Last updated: 22 December 2026

This covers the `oops` program and its Claude plugins, Oops File Recovery and
Oops Undo.

**The developer collects nothing.** There is no account, no analytics and no
server. `oops` does not send your files or any other data to the developer.

## What is stored, and where

`oops` keeps copies of the files you or your AI agent tell it to snapshot, so they
can be restored. Those files may contain personal data. It also records file names,
sizes, dates and permissions. If you turn on automatic snapshots, it records a
shortened version of each command the agent ran.

All of this stays on your computer, unencrypted, in `~/.local/share/oops` or the
folder you set with `OOPS_HOME`. On Linux and macOS only your user account can read
it. If you install the optional vault, a second copy is kept in `/var/lib/oops`.

## How long it is kept

- Snapshots thin out over time and are removed after a year, except the newest one
  of each folder, which stays until you delete it.
- The vault removes copies after 30 days, but keeps the three newest per folder.

To delete everything, remove the storage folder. If you installed the vault, run
`sudo oops vault uninstall` and remove `/var/lib/oops` too.

## Your AI agent

When an agent such as Claude runs `oops`, it sees the output, which includes file
names and folder paths but not file contents. That becomes part of your conversation
and is handled under your AI provider's own privacy policy.

## Downloads

Installing `oops` downloads it from GitHub, which has its own
[privacy statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement).
After that, `oops` does not use the internet. `oops ui` opens a page that only your
own computer can reach.

## Questions and changes

Ask at https://github.com/dev-adalz/oops/issues. Changes to this policy appear in
this file's history.
