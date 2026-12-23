# oops

**Claude just deleted your files. Type `oops undo`.**

![An agent told to tidy a desktop deletes 15,000 photos. Typing oops undo brings them all back.](docs/demo.gif)

<sub>The agent's lines are a re-enactment. The `oops undo` output is real, from 15,000 small test files.</sub>

Ctrl+Z for AI agents. Set it up once, and `oops` snapshots your files around each
step that could change them, so there is something to go back to.

An agent told to tidy a desktop
[deleted about 15 years of family photos](https://ucstrategies.com/news/i-nearly-had-a-heart-attack-claude-ai-wipes-15000-family-photos-in-minutes/).
Another [wiped a professor's syllabus and a year of lecture notes](https://www.tomshardware.com/tech-industry/artificial-intelligence/rogue-claude-ai-tasked-with-renumbering-pages-accidentally-deletes-law-professors-entire-syllabus-one-year-of-lecture-notes-youre-right-to-be-angry-i-deleted-your-files-through-my-own-carelessness-humbled-agent-admits).
Both got their files back, but only because iCloud and Dropbox still had copies.
Most folders have no such luck.

`rm` has no recycle bin. `oops` gives you one.

## Install

macOS and Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/dev-adalz/oops/main/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/dev-adalz/oops/main/install.ps1 | iex
```

Then:

```sh
oops demo                  # watch a disaster and a rescue in a throwaway folder
oops setup claude          # snapshot around every Claude Code step
oops setup pi              # the same for the pi coding agent
oops protect ~/Documents   # always watch the folders you care about
```

If you write your own skills, run `oops protect ~/.claude/skills` too, and the same
for `~/.agents/skills` if you have it. They sit outside your project, so a script
could change them unnoticed. Don't
protect all of `~/.claude`: your session transcripts are in there and change
all the time.

Prefer a Claude Code plugin? Install `oops` as above, then use this instead of
`oops setup claude`:

```
/plugin install oops-undo --marketplace dev-adalz/oops
```

To update, run the install command again. If you use [the vault](#the-vault-linux-with-systemd),
also run its install command again. Versions before 0.4 cannot restore big
files saved by 0.4 or later, so avoid going back.

## Isn't that what git is for?

Git brings back what you committed. `oops` is for the rest:

- **Files outside a repo:** your desktop, downloads, photos and documents.
- **Files git doesn't track:** `.env`, local databases, that script you never added.
- **Work you haven't committed**, when an agent runs `git reset --hard`.

Claude Code's own `/rewind` [doesn't track](https://code.claude.com/docs/en/checkpointing#limitations)
files that only shell commands such as `rm` and `mv` touched. `oops` does.

## When something goes wrong

| | |
|---|---|
| `oops undo` | Go back to the last save, or to before the agent started |
| `oops undo --agent` | Undo only what the agent did and **keep your own edits** |
| `oops find beach.jpg` | Find a lost file in any snapshot |
| `oops ui` | See what each step did and click to go back |
| `oops redo` | Changed your mind? Undo the undo |

![The timeline: each agent step, the photos it deleted, and buttons to go back](docs/timeline.png)

## Why agents like it

- **MCP server built in**: save, diff, undo, redo, find and list.
- **Short answers.** 15,000 deleted files become a count, the folders and a few
  examples, so the agent's context isn't flooded.
- **Errors say what to do next**, with stable codes and exit statuses.
- **It asks first.** If a command would delete something that could not be backed
  up, Claude Code or pi stops and asks you.

`oops setup` prints the config for other MCP agents, and `oops guide` prints
instructions for any agent that can run commands.

## Fast enough to leave on

50,000 files (487 MB), 24-core machine, Linux on WSL2, files already in memory:

| | |
|---|---|
| Agent runs a command that only reads | 4 ms |
| Snapshot before any other command | 57 ms |
| First save | 0.7 s |
| Restore the whole deleted folder | 0.9 s |

A snapshot is also taken after each step. Run `scripts/bench.sh` for your own numbers.
Windows is much slower with many small files: expect seconds, not milliseconds.

## Easy on your disk

- **Files that don't change take no extra space**, however many snapshots there are.
- **Big files store only what changed.** Eleven versions of a 113 MB database, with
  small edits in between, take about 160 MB instead of 1.2 GB.
- **It leaves you room.** Automatic snapshots stop, with a warning,
  rather than leave less than 5 GB free (`OOPS_MIN_FREE`).
- **It cleans up after itself.** Everything is kept for a day, then one snapshot a
  day for a month, then one a week for a year.

Cleanup runs about once a day and aims for 50 GB in total (`OOPS_MAX_STORE`). It
never removes anything from the last 24 hours, so a heavy day can go over that.
Set `OOPS_HOME` to keep snapshots on another disk; the vault does not cover those.

## How it works

Saved files are stored once, named by their SHA-256. Files whose size, dates and
inode have not changed are not read again. Around each agent step, oops saves the
working folder, your protected folders and any path the command names. Comparing
the snapshots before and after shows which changes were the agent's.

Files over 8 MB are split into parts where their content says to, and each part is
stored once. Smaller files, and files that are rewritten completely, such as zips
and re-encoded videos, are stored again in full when they change.

### The vault (Linux with systemd)

An agent that runs `rm -rf ~` takes oops's storage with it. The vault is a small
root service that keeps every copy where your own programs cannot delete it, using
no extra disk space if `/var/lib` and your home folder are on the same disk:

```sh
sudo "$(command -v oops)" vault install
oops vault sync            # add the snapshots you already have
```

After a wipe, `oops recover` brings everything back.
A service from before 0.4 still works, but big files are stored in full until you
update it.

## Know the limits

- **It is not a backup.** Everything stays on this computer. A dead disk takes it too.
- Agents can delete things without naming them, for example inside a script. Only
  the working folder and protected folders are covered then.
- If Claude Code runs in your home folder itself, that folder is too big to
  snapshot. Use `oops protect` for what matters.
- Automatic snapshots cover up to 200,000 items per place and copy up to 2 GB at a
  time. If a folder holds more, run `oops save` on it once. After that only the
  changed parts of big files count, as long as no more than 10 GB of files changed
  since the last snapshot. Protected folders can hold more.
- Edits you make while an agent's command is still running count as the agent's.
- The vault guards against accidents, not against malware running as you.
- Snapshots are unencrypted copies in `~/.local/share/oops`, readable by your
  account only on Linux and macOS.
- Owner, extended attributes and hard links are not restored.
- On Windows, an edit that keeps both a file's size and its date goes unnoticed.
- It undoes files only, not emails, databases on servers or anything online.

## Build

Go 1.27 or newer, no other dependencies: `CGO_ENABLED=0 go build -o oops . && go test ./...`

MIT licensed. Bug reports with a way to reproduce them are very welcome.
