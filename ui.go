package main

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed ui.html
var uiPage []byte

type uiStep struct {
	Tool    string   `json:"tool"`
	What    string   `json:"what"`
	Time    int64    `json:"time"` // ms
	Changes *Changes `json:"changes,omitempty"`
	Root    string   `json:"root,omitempty"`
	ID      string   `json:"id,omitempty"`
}

type uiSession struct {
	ID    string   `json:"id"`
	Start int64    `json:"start"`
	End   int64    `json:"end"`
	Steps []uiStep `json:"steps"`
	More  int      `json:"more,omitempty"`
}

type uiState struct {
	Sessions  []uiSession `json:"sessions"`
	Saves     []ListItem  `json:"saves"`
	Protected []string    `json:"protected"`
	Vault     bool        `json:"vault"`
}

func (s *Store) state() (*uiState, error) {
	st := &uiState{Sessions: []uiSession{}, Saves: []ListItem{}, Protected: append([]string{}, protectedList()...), Vault: vaultPresent()}
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		if m.Kind != "auto" && len(st.Saves) < 200 {
			st.Saves = append(st.Saves, item(m))
		}
	}
	for _, j := range head(s.sessions(), 20) {
		u := uiSession{ID: j[0].Session, Start: j[0].Time / 1e6, End: j[len(j)-1].Time / 1e6, Steps: []uiStep{}}
		post := map[string]Step{}
		for _, x := range j {
			if x.Phase == "post" {
				post[x.ID] = x
			}
		}
		for i := len(j) - 1; i >= 0; i-- { // newest first; steps that changed nothing are left out
			a := j[i]
			b, ok := post[a.ID]
			if a.Phase != "pre" || !ok {
				continue
			}
			for _, x := range a.Snaps {
				for _, y := range b.Snaps {
					if x.Root != y.Root || x.Scope != y.Scope || x.ID == y.ID {
						continue
					}
					if len(u.Steps) >= 100 {
						u.More++
						continue
					}
					ma, e1 := s.byID(x.ID)
					mb, e2 := s.byID(y.ID)
					if e1 != nil || e2 != nil {
						continue
					}
					ea, e1 := s.readEntries(ma)
					eb, e2 := s.readEntries(mb)
					if e1 != nil || e2 != nil {
						continue
					}
					ch, _ := compare(ea, eb)
					c := summarize(ch, 60)
					if c.Total > 0 {
						u.Steps = append(u.Steps, uiStep{a.Tool, a.What, a.Time / 1e6, &c, x.Root, x.ID})
					}
				}
			}
		}
		if len(u.Steps) > 0 {
			st.Sessions = append(st.Sessions, u)
		}
	}
	return st, nil
}

var pictures = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp"}

func uiHandler(token, host string) http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any, err error) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(400)
			v = errJSON(asFail(err))
		}
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(uiPage)
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		s, err := openStore(false)
		if err != nil {
			reply(w, nil, err)
			return
		}
		defer s.close()
		v, err := s.state()
		reply(w, v, err)
	})
	mux.HandleFunc("GET /api/find", func(w http.ResponseWriter, r *http.Request) {
		v, err := doFind(r.URL.Query().Get("q"), 100)
		reply(w, v, err)
	})
	mux.HandleFunc("GET /api/picture", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		typ := pictures[strings.ToLower(path.Ext(q.Get("p")))]
		if typ == "" {
			http.NotFound(w, r)
			return
		}
		s, err := openStore(false)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer s.close()
		m, err := s.byID(q.Get("id"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		es, _ := s.readEntries(m)
		for i := range es {
			if es[i].Path == q.Get("p") && es[i].Kind == kindFile {
				f, err := os.Open(s.objPath(es[i].Hash))
				if err != nil {
					break
				}
				defer f.Close()
				w.Header().Set("Content-Type", typ)
				w.Header().Set("Cache-Control", "private, max-age=3600")
				io.Copy(w, f)
				return
			}
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("POST /api/undo", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			ID      string `json:"id"`
			Path    string `json:"path"`
			Session string `json:"session"`
			Agent   bool   `json:"agent"`
			Redo    bool   `json:"redo"`
			Dry     bool   `json:"dry"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q); err != nil {
			reply(w, nil, err)
			return
		}
		o := undoOpts{path: q.Path, id: q.ID, dry: q.Dry, redo: q.Redo, limit: 60, lim: Limits{Bytes: defaultMaxBytes, Files: defaultMaxFiles}}
		var v any
		var err error
		switch {
		case q.Path != "" && !filepath.IsAbs(q.Path):
			err = usage("path must be absolute")
		case q.Session != "":
			v, err = undoSession(q.Session, q.Agent, o)
		case q.ID != "":
			v, err = doUndo(o)
		default:
			err = usage("nothing chosen")
		}
		reply(w, v, err)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if r.Host != host { // another website pointing its name at this computer
			http.Error(w, "wrong host", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			t := r.Header.Get("X-Oops-Token")
			if r.URL.Path == "/api/picture" {
				t = r.URL.Query().Get("t")
			}
			if subtle.ConstantTimeCompare([]byte(t), []byte(token)) != 1 {
				http.Error(w, "missing token", http.StatusForbidden)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func runUI(open bool, port int, out io.Writer) error {
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	token := randHex(16)
	url := fmt.Sprintf("http://%s/#%s", l.Addr(), token)
	fmt.Fprintf(out, "Timeline: %s\nPress Ctrl+C to stop.\n", url)
	if open {
		for _, c := range openers {
			if p, err := exec.LookPath(c[0]); err == nil {
				cmd := exec.Command(p, append(c[1:], url)...)
				if cmd.Start() == nil {
					go cmd.Wait()
					break
				}
			}
		}
	}
	srv := &http.Server{Handler: uiHandler(token, l.Addr().String()), ReadHeaderTimeout: 5 * time.Second}
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
