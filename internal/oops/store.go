package oops

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Store layout:
//
//	objects/ab/cdef...   file contents, named by SHA-256 (big files: see parts.go)
//	snaps/<root>/<id>    one manifest per snapshot
type Store struct {
	dir  string
	lock *os.File
	// adding, when set, is asked before each new part of a file is written.
	adding func(n int64) error
}

type Meta struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"` // "save", "auto" (around an agent's step) or "undo" (taken before an undo)
	Root    string   `json:"root"`
	Time    int64    `json:"time"` // unix nanoseconds
	Msg     string   `json:"msg,omitempty"`
	Files   int      `json:"files"`
	Bytes   int64    `json:"bytes"`
	Scope   string   `json:"scope,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
	Sparse  bool     `json:"sparse,omitempty"` // lists individual paths and says nothing about others
	Group   string   `json:"group,omitempty"`  // undo copies that belong to one undo
	path    string
}

func storePath() string {
	d := os.Getenv("OOPS_HOME")
	if d == "" {
		d = os.Getenv("XDG_DATA_HOME")
		if d == "" {
			h, _ := os.UserHomeDir()
			d = filepath.Join(h, ".local", "share")
		}
		d = filepath.Join(d, "oops")
	}
	d, _ = filepath.Abs(d)
	return realPath(d)
}

// realPath resolves symlinks, tolerating path components that do not exist.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(realPath(parent), filepath.Base(p))
}

func openStore(exclusive bool) (*Store, error) { return openStoreWait(exclusive, true) }

func openStoreWait(exclusive, wait bool) (*Store, error) {
	s := &Store{dir: storePath()}
	for _, d := range []string{"objects", "snaps", "tmp", "steps"} {
		if err := os.MkdirAll(filepath.Join(s.dir, d), 0700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, exclusive, wait); err != nil {
		f.Close()
		return nil, err
	}
	s.lock = f
	return s, nil
}

func (s *Store) close() { s.lock.Close() }

func (s *Store) objPath(h [32]byte) string {
	x := hex.EncodeToString(h[:])
	return filepath.Join(s.dir, "objects", x[:2], x[2:])
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) has(h [32]byte, size int64) bool {
	return sizeIs(s.objPath(h), size) || s.hasParts(h, size)
}

// put copies f into the store. Small files are hashed in memory first, so
// content we already hold costs no write at all.
func (s *Store) put(f *os.File, h hash.Hash, buf []byte, out *[32]byte) (n, stored int64, readErr, err error) {
	k, readErr := io.ReadFull(f, buf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return 0, 0, readErr, nil
	}
	whole := readErr != nil
	if !whole {
		if fi, err := f.Stat(); err == nil && fi.Size() >= bigFile && vaultTakesParts() {
			return s.putParts(f, fi.Size(), buf[:k], h, out)
		}
	}
	h.Write(buf[:k])
	n = int64(k)
	if whole {
		h.Sum(out[:0])
		if s.has(*out, n) {
			return n, 0, nil, nil
		}
	}
	tmp := filepath.Join(s.dir, "tmp", randHex(12))
	t, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, nil, err
	}
	defer os.Remove(tmp)
	defer t.Close()
	if _, err = t.Write(buf[:k]); err != nil {
		return 0, 0, nil, err
	}
	for !whole {
		k, rerr := f.Read(buf)
		if k > 0 {
			h.Write(buf[:k])
			if _, err = t.Write(buf[:k]); err != nil {
				return 0, 0, nil, err
			}
			n += int64(k)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, 0, rerr, nil
		}
	}
	h.Sum(out[:0])
	if s.has(*out, n) {
		return n, 0, nil, nil
	}
	if err = t.Close(); err != nil {
		return 0, 0, nil, err
	}
	return n, n, nil, moveIn(tmp, s.objPath(*out), n)
}

func moveIn(tmp, dst string, size int64) error {
	err := os.Rename(tmp, dst)
	if os.IsNotExist(err) {
		if err = os.MkdirAll(filepath.Dir(dst), 0700); err == nil {
			err = os.Rename(tmp, dst)
		}
	}
	// Someone else may be storing or reading the same content right now, and
	// Windows refuses to replace a file in use. Theirs is as good as ours.
	for i := 0; err != nil && i < 20; i++ {
		if sizeIs(dst, size) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
		err = os.Rename(tmp, dst)
	}
	return err
}

const magic = "OOPS1\n"

func rootKey(root string) string {
	h := sha256.Sum256([]byte(root))
	return hex.EncodeToString(h[:10])
}

func (s *Store) writeSnap(m *Meta, es []Entry) error {
	var b bytes.Buffer
	b.WriteString(magic)
	var v []byte
	str := func(x string) {
		v = binary.AppendUvarint(v[:0], uint64(len(x)))
		b.Write(v)
		b.WriteString(x)
	}
	dir := filepath.Join(s.dir, "snaps", rootKey(m.Root))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for {
		m.ID = randHex(4)
		m.path = filepath.Join(dir, m.ID)
		if _, err := s.byID(m.ID); err != nil {
			break
		}
	}
	js, err := json.Marshal(m)
	if err != nil {
		return err
	}
	str(string(js))
	v = binary.AppendUvarint(v[:0], uint64(len(es)))
	b.Write(v)
	for i := range es {
		e := &es[i]
		str(e.Path)
		b.WriteByte(e.Kind)
		v = binary.AppendUvarint(v[:0], uint64(e.Mode))
		v = binary.AppendVarint(v, e.Mtime)
		switch e.Kind {
		case kindFile:
			v = binary.AppendVarint(v, e.Size)
			v = binary.AppendVarint(v, e.Ctime)
			v = binary.AppendUvarint(v, e.Ino)
			v = append(v, e.Hash[:]...)
		case kindLink:
			v = binary.AppendUvarint(v, uint64(len(e.Link)))
			v = append(v, e.Link...)
		}
		b.Write(v)
	}
	sum := sha256.Sum256(b.Bytes())
	b.Write(sum[:])
	tmp := filepath.Join(s.dir, "tmp", randHex(12))
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = patiently(func() error { return os.Rename(tmp, m.path) }); err == nil {
		vaultSeal(m)
	}
	return err
}

// patiently runs f again for up to two seconds while it fails because another
// program is using the file. On Windows, virus scanners and search indexing do
// that to new files for a moment.
func patiently(f func() error) error {
	err := f()
	for end := time.Now().Add(2 * time.Second); inUse(err) && time.Now().Before(end); err = f() {
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// openOwn and readOwn are for oops's own files.
func openOwn(p string) (f *os.File, err error) {
	err = patiently(func() error { f, err = os.Open(p); return err })
	return
}

func readOwn(p string) (b []byte, err error) {
	err = patiently(func() error { b, err = os.ReadFile(p); return err })
	return
}

func (s *Store) readMeta(p string) (*Meta, error) {
	f, err := openOwn(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	head := make([]byte, len(magic))
	if _, err := io.ReadFull(r, head); err != nil || string(head) != magic {
		return nil, errors.New("damaged snapshot " + p)
	}
	n, err := binary.ReadUvarint(r)
	if err != nil || n > 1<<24 {
		return nil, errors.New("damaged snapshot " + p)
	}
	js := make([]byte, n)
	if _, err := io.ReadFull(r, js); err != nil {
		return nil, err
	}
	m := &Meta{path: p}
	return m, json.Unmarshal(js, m)
}

func (s *Store) readEntries(m *Meta) (es []Entry, err error) {
	bad := errors.New("snapshot " + m.ID + " is damaged")
	b, err := readOwn(m.path)
	if err != nil {
		return nil, err
	}
	if es, err = decode(b); err != nil {
		return nil, bad
	}
	return es, nil
}

func decode(b []byte) (es []Entry, err error) {
	bad := errors.New("damaged snapshot")
	if len(b) < len(magic)+32 {
		return nil, bad
	}
	body := b[:len(b)-32]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], b[len(b)-32:]) {
		return nil, bad
	}
	// The checksum matched, so the bytes are what we wrote; recover only
	// guards against a manifest from an incompatible version.
	defer func() {
		if recover() != nil {
			es, err = nil, bad
		}
	}()
	b = body[len(magic):]
	u := func() uint64 {
		v, n := binary.Uvarint(b)
		b = b[n:]
		return v
	}
	i := func() int64 {
		v, n := binary.Varint(b)
		b = b[n:]
		return v
	}
	text := string(body) // one allocation shared by every path
	str := func() string {
		n := int(u())
		at := len(body) - len(b)
		b = b[n:]
		return text[at : at+n]
	}
	str()
	es = make([]Entry, u())
	for k := range es {
		e := &es[k]
		e.Path = str()
		e.Kind = b[0]
		b = b[1:]
		e.Mode = uint32(u())
		e.Mtime = i()
		switch e.Kind {
		case kindFile:
			e.Size, e.Ctime, e.Ino = i(), i(), u()
			b = b[copy(e.Hash[:], b):]
		case kindLink:
			e.Link = str()
		}
	}
	return es, nil
}

// snaps lists snapshots newest first. With roots given, only those roots.
func (s *Store) snaps(roots ...string) ([]*Meta, error) {
	var dirs []string
	if len(roots) == 0 {
		dirs, _ = filepath.Glob(filepath.Join(s.dir, "snaps", "*"))
	}
	for _, r := range roots {
		dirs = append(dirs, filepath.Join(s.dir, "snaps", rootKey(r)))
	}
	var out []*Meta
	for _, d := range dirs {
		des, err := os.ReadDir(d)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, de := range des {
			m, err := s.readMeta(filepath.Join(d, de.Name()))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out, nil
}

func (s *Store) byID(id string) (*Meta, error) {
	if len(id) == 8 && strings.Trim(id, "0123456789abcdef") == "" {
		if ps, _ := filepath.Glob(filepath.Join(s.dir, "snaps", "*", id)); len(ps) == 1 {
			return s.readMeta(ps[0])
		}
	}
	return nil, fail("not_found", "no snapshot "+id, "run `oops list` to see snapshot ids")
}

func ancestors(p string) []string {
	out := []string{p}
	for filepath.Dir(p) != p {
		p = filepath.Dir(p)
		out = append(out, p)
	}
	return out
}
