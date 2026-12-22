#!/bin/sh
# Says so once per session if the oops program is missing. Changes nothing.
if ! command -v oops >/dev/null 2>&1; then
  echo '{"systemMessage": "oops-undo: the oops program is not installed or not on your PATH, so nothing is being backed up. Install it from https://github.com/dev-adalz/oops and restart Claude Code."}'
fi
