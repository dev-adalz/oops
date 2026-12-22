// Command bundle packs the release binaries into one MCP bundle (.mcpb) and
// writes the matching server.json for the MCP registry.
//
//	go run ./tools/bundle <version> <dist folder>
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

const about = "Undo for files an AI agent deletes or changes: save, diff, undo, redo, find."

// launcher picks the right Linux build; bundles only distinguish systems.
const launcher = `#!/bin/sh
dir=$(dirname "$0")
case $(uname -m) in
  aarch64 | arm64) exec "$dir/oops-linux-arm64" "$@" ;;
  *) exec "$dir/oops-linux-amd64" "$@" ;;
esac
`

func main() {
	log.SetFlags(0)
	if len(os.Args) != 3 {
		log.Fatal("usage: bundle <version> <dist folder>")
	}
	version, dist := os.Args[1], os.Args[2]
	read := func(n string) []byte {
		b, err := os.ReadFile(filepath.Join(dist, n))
		if err != nil {
			log.Fatal(err)
		}
		return b
	}
	type tool struct {
		Name string `json:"name"`
		Desc string `json:"description"`
	}
	cmd := func(f string) map[string]any { return map[string]any{"command": "${__dirname}/server/" + f} }
	manifest := map[string]any{
		"manifest_version": "0.3", "name": "oops", "display_name": "Oops Undo", "version": version, "description": about,
		"author":     map[string]string{"name": "Adal Bhuiyan", "url": "https://github.com/dev-adalz"},
		"repository": map[string]string{"type": "git", "url": "https://github.com/dev-adalz/oops"},
		"homepage":   "https://github.com/dev-adalz/oops", "license": "MIT", "keywords": []string{"undo", "files", "snapshot"},
		"server": map[string]any{"type": "binary", "entry_point": "server/oops-linux", "mcp_config": map[string]any{
			"command": "${__dirname}/server/oops-linux", "args": []string{"mcp"}, "env": map[string]string{},
			"platform_overrides": map[string]any{"darwin": cmd("oops-macos"), "win32": cmd("oops.exe")}}},
		"tools": []tool{{"save", "Snapshot a file or folder"}, {"diff", "List what changed since a snapshot"}, {"undo", "Put files back"},
			{"redo", "Reverse the last undo"}, {"find", "Find a lost file in every snapshot"}, {"list", "List snapshots"}},
		"compatibility": map[string]any{"platforms": []string{"darwin", "win32", "linux"}},
	}
	mj, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	add := func(name string, mode os.FileMode, b []byte) {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(mode)
		w, err := z.CreateHeader(h)
		if err == nil {
			_, err = w.Write(b)
		}
		if err != nil {
			log.Fatal(err)
		}
	}
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		log.Fatal(err)
	}
	add("manifest.json", 0644, mj)
	add("LICENSE", 0644, license)
	add("server/oops-linux", 0755, []byte(launcher))
	add("server/oops-linux-amd64", 0755, read("oops-linux-amd64"))
	add("server/oops-linux-arm64", 0755, read("oops-linux-arm64"))
	add("server/oops-macos", 0755, universal(read("oops-darwin-amd64"), read("oops-darwin-arm64")))
	add("server/oops.exe", 0755, read("oops-windows-amd64.exe"))
	if err := z.Close(); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "oops.mcpb"), out.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
	server := map[string]any{
		"$schema": "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json",
		"name":    "io.github.dev-adalz/oops", "title": "Oops Undo", "description": about, "version": version,
		"repository": map[string]string{"url": "https://github.com/dev-adalz/oops", "source": "github"},
		"packages": []any{map[string]any{"registryType": "mcpb",
			"identifier": "https://github.com/dev-adalz/oops/releases/download/v" + version + "/oops.mcpb",
			"fileSha256": fmt.Sprintf("%x", sha256.Sum256(out.Bytes())), "transport": map[string]string{"type": "stdio"}}},
	}
	sj, _ := json.MarshalIndent(server, "", "  ")
	if err := os.WriteFile(filepath.Join(dist, "server.json"), append(sj, '\n'), 0644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("oops.mcpb %.1f MB\n", float64(out.Len())/1e6)
}

// universal joins an Intel and an Apple silicon build into one macOS program.
// Each part keeps its own signature.
func universal(amd, arm []byte) []byte {
	const align = 14 // 16 KB pages
	up := func(n int) int { return (n + 1<<align - 1) &^ (1<<align - 1) }
	a := up(8 + 2*20)
	b := up(a + len(amd))
	out := make([]byte, b+len(arm))
	for i, v := range []uint32{0xcafebabe, 2,
		0x01000007, 3, uint32(a), uint32(len(amd)), align,
		0x0100000c, 0, uint32(b), uint32(len(arm)), align} {
		binary.BigEndian.PutUint32(out[i*4:], v)
	}
	copy(out[a:], amd)
	copy(out[b:], arm)
	return out
}
