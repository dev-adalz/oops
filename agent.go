package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
)

// A small MCP server: newline-delimited JSON-RPC 2.0 over stdio.

type rpcIn struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

func tool(name, desc string, readOnly, destructive bool, required []string, props map[string]any) map[string]any {
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if required != nil {
		schema["required"] = required
	}
	return map[string]any{"name": name, "description": desc, "inputSchema": schema,
		"annotations": map[string]any{"readOnlyHint": readOnly, "destructiveHint": destructive, "openWorldHint": false}}
}

func toolList() []map[string]any {
	path := prop("string", "Absolute path to a folder, or to one file or subfolder inside a saved folder")
	id := prop("string", "Snapshot id; default is the latest save covering path")
	limit := prop("integer", "Max paths to return (default 40, 0 = all)")
	need := []string{"path"}
	return []map[string]any{
		tool("save", "Snapshot a folder so anything done to it can be undone, including by shell commands. Call before changing, moving or deleting a user's files. Fast to repeat.", false, false, need,
			map[string]any{"path": prop("string", "Absolute path of the folder"), "note": prop("string", "What you are about to do"),
				"exclude": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names or globs to leave out"}}),
		tool("diff", "List what was deleted, modified, added or moved since a save. Call after finishing to confirm only intended changes happened.", true, false, need,
			map[string]any{"path": path, "id": id, "limit": limit}),
		tool("undo", "Put path back as it was at the save. Reverts EVERY change under path since then, including the user's own, so pass the narrowest path. Can be reversed with redo.", false, true, need,
			map[string]any{"path": path, "id": id, "limit": limit, "dry_run": prop("boolean", "Only show what would be reverted"),
				"keep_new": prop("boolean", "Do not remove files created since the save")}),
		tool("redo", "Reverse the last undo of path.", false, true, need, map[string]any{"path": path, "limit": limit}),
		tool("list", "List snapshots, newest first.", true, false, nil, map[string]any{"path": path, "limit": limit}),
	}
}

func callTool(name string, raw json.RawMessage) (any, error) {
	var a struct {
		Path    string   `json:"path"`
		ID      string   `json:"id"`
		Note    string   `json:"note"`
		Exclude []string `json:"exclude"`
		Limit   *int     `json:"limit"`
		Dry     bool     `json:"dry_run"`
		KeepNew bool     `json:"keep_new"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fail("usage", "bad arguments: "+err.Error(), "check the tool's input schema")
		}
	}
	limit := 40
	if a.Limit != nil {
		limit = *a.Limit
	}
	// The server's working directory means nothing to the agent.
	if (a.Path == "" && name != "list") || (a.Path != "" && a.Path[0] != '/') {
		return nil, fail("usage", "path must be absolute", "pass the full path, starting with /")
	}
	lim := Limits{defaultMaxBytes, defaultMaxFiles}
	switch name {
	case "save":
		return doSave(a.Path, a.Note, a.Exclude, lim)
	case "diff":
		return doDiff(a.Path, a.ID, limit)
	case "undo", "redo":
		return doUndo(undoOpts{path: a.Path, id: a.ID, redo: name == "redo", dry: a.Dry, keepNew: a.KeepNew, limit: limit, lim: lim})
	case "list":
		return doList(a.Path, limit)
	}
	return nil, fail("usage", "unknown tool "+name, "")
}

func serveMCP(in io.Reader, out io.Writer) {
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			if resp := handleRPC(line); resp != nil {
				writeJSON(out, resp)
			}
		}
		if err != nil {
			return
		}
	}
}

func handleRPC(line []byte) map[string]any {
	var q rpcIn
	resp := map[string]any{"jsonrpc": "2.0", "id": nil}
	if json.Unmarshal(line, &q) != nil {
		resp["error"] = map[string]any{"code": -32700, "message": "parse error"}
		return resp
	}
	if q.ID == nil {
		return nil // a notification
	}
	resp["id"] = q.ID
	switch q.Method {
	case "initialize":
		var p struct {
			V string `json:"protocolVersion"`
		}
		json.Unmarshal(q.Params, &p)
		switch p.V {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			p.V = "2025-06-18"
		}
		resp["result"] = map[string]any{"protocolVersion": p.V, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo":   map[string]any{"name": "oops", "version": version},
			"instructions": "Undo for the user's files. Call save on a folder before changing, moving or deleting anything in it, diff afterwards, and undo on the narrowest path if something went wrong."}
	case "ping":
		resp["result"] = map[string]any{}
	case "tools/list":
		resp["result"] = map[string]any{"tools": toolList()}
	case "tools/call":
		var p struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"arguments"`
		}
		json.Unmarshal(q.Params, &p)
		v, err := callTool(p.Name, p.Args)
		if err != nil {
			v = errJSON(asFail(err))
		}
		js, _ := json.Marshal(v)
		resp["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(js)}}, "isError": err != nil}
	default:
		resp["error"] = map[string]any{"code": -32601, "message": "unknown method " + q.Method}
	}
	return resp
}

// runHook is a Claude Code PreToolUse hook: it saves the working folder before
// a tool runs. It never blocks the tool, but says so when there is no backup.
func runHook(in io.Reader, out io.Writer) {
	var h struct {
		Cwd  string `json:"cwd"`
		Tool string `json:"tool_name"`
	}
	err := json.NewDecoder(in).Decode(&h)
	if err == nil && h.Cwd == "" {
		err = fail("usage", "no working folder given", "")
	}
	if err == nil {
		_, err = doSave(h.Cwd, "", nil, Limits{Bytes: 2e9, Files: 200_000})
	}
	if err != nil {
		writeJSON(out, map[string]string{"systemMessage": "oops could not back up " + strconv.Quote(h.Cwd) + ": " + err.Error()})
	}
}

func setupText() string {
	exe, err := os.Executable()
	if err != nil {
		exe = "oops"
	}
	q, _ := json.Marshal(exe)
	hook, _ := json.Marshal(strconv.Quote(exe) + " hook")
	return fmt.Sprintf(`Nothing has been changed. Pick what you want:

1. Give Claude Code the undo tools:
     claude mcp add --scope user oops -- %q mcp

2. Other MCP agents: add this to their server config
     {"mcpServers": {"oops": {"command": %s, "args": ["mcp"]}}}

3. Automatic backup before every risky step (Claude Code settings.json).
   It covers the folder Claude is working in, up to 200,000 items and 2 GB
   of new data per step:
     {"hooks": {"PreToolUse": [{"matcher": "Bash|Write|Edit|NotebookEdit",
       "hooks": [{"type": "command", "command": %s}]}]}}

4. Any other agent that can run commands: paste in the output of
     oops guide
`, exe, q, hook)
}
