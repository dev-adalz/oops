package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Big files are stored as parts, so a small edit costs a few parts rather than
// another full copy:
//
//	parts/ab/cdef...   one part, named by its own SHA-256
//	big/ab/cdef...     the list of parts of one file, named by the file's SHA-256
//
// They live outside objects/ because versions before 0.4 delete whatever they do
// not recognise in there. Snapshots look the same either way.
var bigFile int64 = 8 << 20

const bigMagic = "OOPSB1\n"

// errBadList means the checksum is wrong, as after a power cut. Such a list
// protects nothing: the file cannot be put together without it.
var errBadList = errors.New("damaged list of parts")

type part struct {
	hash [32]byte
	size int64
}

func shard(dir, kind string, h [32]byte) string {
	x := hex.EncodeToString(h[:])
	return filepath.Join(dir, kind, x[:2], x[2:])
}

func (s *Store) partPath(h [32]byte) string { return shard(s.dir, "parts", h) }
func (s *Store) bigPath(h [32]byte) string  { return shard(s.dir, "big", h) }

func encodeParts(ps []part) []byte {
	var total int64
	for _, p := range ps {
		total += p.size
	}
	b := []byte(bigMagic)
	b = binary.AppendUvarint(b, uint64(total))
	b = binary.AppendUvarint(b, uint64(len(ps)))
	for _, p := range ps {
		b = append(b, p.hash[:]...)
		b = binary.AppendUvarint(b, uint64(p.size))
	}
	sum := sha256.Sum256(b)
	return append(b, sum[:]...)
}

func decodeParts(b []byte) ([]part, int64, error) {
	bad := errBadList
	if len(b) < len(bigMagic)+32 || string(b[:len(bigMagic)]) != bigMagic {
		return nil, 0, bad
	}
	body := b[:len(b)-32]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:], b[len(b)-32:]) {
		return nil, 0, bad
	}
	r := bytes.NewReader(body[len(bigMagic):])
	total, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, 0, bad
	}
	n, err := binary.ReadUvarint(r)
	if err != nil || n > uint64(r.Len())/33 {
		return nil, 0, bad
	}
	ps := make([]part, n)
	var sum int64
	for i := range ps {
		if _, err := io.ReadFull(r, ps[i].hash[:]); err != nil {
			return nil, 0, bad
		}
		z, err := binary.ReadUvarint(r)
		if err != nil || z > 1<<30 {
			return nil, 0, bad
		}
		ps[i].size = int64(z)
		sum += int64(z)
	}
	if r.Len() != 0 || sum != int64(total) {
		return nil, 0, bad
	}
	return ps, sum, nil
}

func (s *Store) readParts(h [32]byte) ([]part, int64, error) {
	b, err := os.ReadFile(s.bigPath(h))
	if err != nil {
		return nil, 0, err
	}
	return decodeParts(b)
}

func sizeIs(p string, size int64) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Size() == size
}

func (s *Store) hasParts(h [32]byte, size int64) bool {
	ps, total, err := s.readParts(h)
	if err != nil || total != size {
		return false
	}
	for _, p := range ps {
		if !sizeIs(s.partPath(p.hash), p.size) {
			return false
		}
	}
	return true
}

// open reads a stored file, whole or in parts. Callers check the hash.
func (s *Store) open(h [32]byte) (io.ReadCloser, error) {
	f, err := os.Open(s.objPath(h))
	if !os.IsNotExist(err) {
		return f, err
	}
	ps, _, e := s.readParts(h)
	if os.IsNotExist(e) {
		return nil, err
	}
	if e != nil {
		return nil, e
	}
	return &partReader{s: s, ps: ps}, nil
}

type partReader struct {
	s  *Store
	ps []part
	f  *os.File
}

func (r *partReader) Read(b []byte) (int, error) {
	for {
		if r.f == nil {
			if len(r.ps) == 0 {
				return 0, io.EOF
			}
			f, err := os.Open(r.s.partPath(r.ps[0].hash))
			if err != nil {
				return 0, err
			}
			r.f, r.ps = f, r.ps[1:]
		}
		n, err := r.f.Read(b)
		if n > 0 {
			return n, nil
		}
		if err != io.EOF {
			return 0, err
		}
		r.Close()
	}
}

func (r *partReader) Close() error {
	if r.f == nil {
		return nil
	}
	f := r.f
	r.f = nil
	return f.Close()
}

// cutter decides where parts end by looking at the content (a rolling "gear"
// hash of the last 64 bytes), so inserting something near the start of a file
// moves the later cuts along with it. Changing any number here, or the table,
// makes every big file be stored in full once more.
type cutter struct {
	min, max int
	bits     uint
}

func cutterFor(size int64) cutter {
	if size >= 1<<30 { // fewer, larger parts
		return cutter{256 << 10, 4 << 20, 20}
	}
	return cutter{32 << 10, 512 << 10, 17}
}

var gear = sync.OnceValue(func() *[256]uint64 {
	var t [256]uint64
	for i := range t {
		h := sha256.Sum256([]byte{'o', 'o', 'p', 's', byte(i)})
		t[i] = binary.LittleEndian.Uint64(h[:])
	}
	return &t
})

// next returns the length of the part b starts with. b holds at least max bytes
// unless the file ends sooner.
func (c cutter) next(b []byte) int {
	if len(b) <= c.min {
		return len(b)
	}
	if len(b) > c.max {
		b = b[:c.max]
	}
	t := gear()
	shift := 64 - c.bits
	var h uint64
	for i := c.min - 64; i < len(b); i++ {
		h = h<<1 + t[b[i]]
		if h>>shift == 0 && i >= c.min {
			return i + 1
		}
	}
	return len(b)
}

// putParts stores what is left of f after head, adding all of it to h.
func (s *Store) putParts(f io.Reader, size int64, head []byte, h hash.Hash, out *[32]byte) (n, stored int64, readErr, err error) {
	c := cutterFor(size)
	buf := make([]byte, 2*c.max)
	f = io.MultiReader(bytes.NewReader(head), f)
	have := 0
	var ps []part
	for end := false; !end; {
		k, rerr := io.ReadFull(f, buf[have:])
		end = rerr == io.EOF || rerr == io.ErrUnexpectedEOF
		if rerr != nil && !end {
			return 0, 0, rerr, nil
		}
		fresh := buf[have : have+k]
		done := make(chan struct{})
		go func() { h.Write(fresh); close(done) }()
		have += k
		n += int64(k)
		at := 0
		for err == nil && at < have && (end || have-at >= c.max) {
			z := c.next(buf[at:have])
			p := part{sha256.Sum256(buf[at : at+z]), int64(z)}
			if dst := s.partPath(p.hash); !sizeIs(dst, p.size) {
				if s.adding != nil {
					err = s.adding(p.size)
				}
				if err == nil {
					err = s.writeNew(dst, buf[at:at+z])
				}
				if err == nil {
					stored += p.size
				}
			}
			ps = append(ps, p)
			at += z
		}
		<-done // it reads buf, which is about to move
		if err != nil {
			return 0, 0, nil, err
		}
		have = copy(buf, buf[at:have])
	}
	h.Sum(out[:0])
	if s.has(*out, n) {
		return n, stored, nil, nil
	}
	return n, stored, nil, s.writeNew(s.bigPath(*out), encodeParts(ps))
}

// writeNew adds a file to the store in one step, so it is never seen half done.
func (s *Store) writeNew(dst string, b []byte) error {
	tmp := filepath.Join(s.dir, "tmp", randHex(12))
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return moveIn(tmp, dst, int64(len(b)))
}

// editedBigFiles adds up the sizes of files in todo whose previous version is
// stored in parts. New files are not among them: those are copied in full.
func (s *Store) editedBigFiles(es []Entry, todo []int, prev []Entry) (n int64) {
	if !vaultTakesParts() {
		return 0
	}
	j := 0
	for _, i := range todo { // both lists are sorted by path
		e := &es[i]
		for j < len(prev) && prev[j].Path < e.Path {
			j++
		}
		if j < len(prev) && e.Size >= bigFile {
			if p := &prev[j]; p.Path == e.Path && p.Kind == kindFile && s.hasParts(p.Hash, p.Size) {
				n += e.Size
			}
		}
	}
	return
}
