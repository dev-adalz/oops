package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The vault is a small root service that keeps a second name (a hard link) for
// everything oops saves, in a folder the user's own programs cannot reach. An
// agent that wipes the home folder, oops's storage included, cannot remove it.
// Hard links mean it needs no extra disk space on the same filesystem.
//
// Protocol, one request per line on a unix socket:
//
//	seal <root>/<id>   journal <name>   list   snap <root>/<id>   obj <sha256>   step <name>
//	big <sha256>   part <sha256>   takes-parts
//
// Every reply is "ok <length>\n<bytes>" or "err <message>\n".

func vaultSock() string {
	if p := os.Getenv("OOPS_VAULT_SOCK"); p != "" {
		return p
	}
	return fmt.Sprintf("/run/oops-vault-%d.sock", os.Getuid())
}

func vaultPresent() bool {
	_, err := os.Stat(vaultSock())
	return err == nil
}

type vaultConn struct {
	c net.Conn
	r *bufio.Reader
}

func dialVault() (*vaultConn, error) {
	c, err := net.DialTimeout("unix", vaultSock(), time.Second)
	if err != nil {
		return nil, err
	}
	return &vaultConn{c, bufio.NewReader(c)}, nil
}

func (v *vaultConn) ask(q string, w io.Writer) error {
	v.c.SetDeadline(time.Now().Add(10 * time.Minute))
	if _, err := io.WriteString(v.c, q+"\n"); err != nil {
		return err
	}
	line, err := v.r.ReadString('\n')
	if err != nil {
		return err
	}
	line = strings.TrimSuffix(line, "\n")
	if n, ok := strings.CutPrefix(line, "ok "); ok {
		size, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			return err
		}
		_, err = io.CopyN(w, v.r, size)
		return err
	}
	return errors.New(strings.TrimPrefix(line, "err "))
}

// vaultInUse: the service only looks after the usual storage folder.
func vaultInUse() bool {
	custom := os.Getenv("OOPS_HOME") != "" || os.Getenv("XDG_DATA_HOME") != ""
	return vaultPresent() && !(custom && os.Getenv("OOPS_VAULT_SOCK") == "")
}

// vaultTakesParts is false for a service installed before 0.4, which would not
// find big files stored in parts. They are stored whole until it is updated.
func vaultTakesParts() bool {
	if !vaultInUse() {
		return true
	}
	v, err := dialVault()
	if err != nil {
		return false
	}
	defer v.c.Close()
	return v.ask("takes-parts", io.Discard) == nil
}

func vaultTell(q string) {
	if !vaultInUse() {
		return
	}
	v, err := dialVault()
	if err == nil {
		defer v.c.Close()
		err = v.ask(q, io.Discard)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "oops: saved, but the vault did not confirm its copy:", err)
	}
}

// vaultSeal waits for the vault, so once a save returns the copy is out of reach.
func vaultSeal(m *Meta)        { vaultTell("seal " + rootKey(m.Root) + "/" + m.ID) }
func vaultJournal(name string) { vaultTell("journal " + name) }

type RecoverResult struct {
	OK    bool   `json:"ok"`
	Snaps int    `json:"snapshots_recovered"`
	Bytes int64  `json:"bytes"`
	Hint  string `json:"hint"`
}

// doRecover rebuilds the user's storage from the vault.
func doRecover() (any, error) {
	v, err := dialVault()
	if err != nil {
		return nil, fail("not_found", "no vault is running", "it has to be installed beforehand: "+vaultInstall())
	}
	defer v.c.Close()
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var list bytes.Buffer
	if err := v.ask("list", &list); err != nil {
		return nil, err
	}
	r := &RecoverResult{OK: true, Hint: "now use oops list, oops find or oops undo"}
	fetch := func(q, dst string) error {
		os.MkdirAll(filepath.Dir(dst), 0700)
		tmp := filepath.Join(s.dir, "tmp", randHex(12))
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer os.Remove(tmp)
		err = v.ask(q, f)
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	}
	for _, line := range strings.Fields(list.String()) {
		if name, ok := strings.CutPrefix(line, "step:"); ok {
			dst := filepath.Join(s.dir, "steps", name)
			if _, err := os.Stat(dst); os.IsNotExist(err) && stepName.MatchString(name) {
				fetch("step "+name, dst)
			}
			continue
		}
		if !snapName.MatchString(line) {
			continue
		}
		dst := filepath.Join(s.dir, "snaps", line)
		if _, err := os.Stat(dst); err == nil {
			if es, err := s.readEntries(&Meta{path: dst}); err == nil && s.complete(es) {
				continue
			}
		}
		var b bytes.Buffer
		if err := v.ask("snap "+line, &b); err != nil {
			return nil, err
		}
		es, err := decode(b.Bytes())
		if err != nil {
			return nil, err
		}
		for i := range es {
			if e := &es[i]; e.Kind == kindFile && !s.has(e.Hash, e.Size) {
				x := hex.EncodeToString(e.Hash[:])
				if err := fetch("obj "+x, s.objPath(e.Hash)); err != nil {
					var list bytes.Buffer
					if v.ask("big "+x, &list) != nil {
						return nil, err
					}
					ps, _, err := decodeParts(list.Bytes())
					if err != nil {
						return nil, err
					}
					for _, p := range ps {
						if dst := s.partPath(p.hash); !sizeIs(dst, p.size) {
							if err := fetch("part "+hex.EncodeToString(p.hash[:]), dst); err != nil {
								return nil, err
							}
						}
					}
					if err := s.writeNew(s.bigPath(e.Hash), list.Bytes()); err != nil {
						return nil, err
					}
				}
				r.Bytes += e.Size
			}
		}
		os.MkdirAll(filepath.Dir(dst), 0700)
		if err := os.WriteFile(dst, b.Bytes(), 0600); err != nil {
			return nil, err
		}
		r.Snaps++
	}
	return r, nil
}

func (s *Store) complete(es []Entry) bool {
	for i := range es {
		if es[i].Kind == kindFile && !s.has(es[i].Hash, es[i].Size) {
			return false
		}
	}
	return true
}

// ---- the service ----

var (
	snapName = regexp.MustCompile(`^[0-9a-f]{20}/[0-9a-f]{8}$`)
	stepName = regexp.MustCompile(`^[0-9a-f]{20}\.jsonl$`)
	objName  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type vault struct {
	uid, gid int
	src, dst string
	mu       sync.RWMutex // held for writing while expiring
	have     sync.Map     // "objects/ab/cdef..." -> true
}

// open opens a file below the user's storage. os.Root keeps it inside, and we
// only ever accept regular files the user owns (or that we sealed earlier), so
// a planted link cannot trick a root process into handing out something else.
func (v *vault) open(rel string) (*os.File, *syscall.Stat_t, error) {
	root, err := os.OpenRoot(v.src)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	var st syscall.Stat_t
	if err = syscall.Fstat(int(f.Fd()), &st); err == nil && !v.accepts(&st) {
		err = errors.New("not a file owned by the user")
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, &st, nil
}

// accepts also takes files exactly as sealFile leaves them. The vault can lose
// its own name for such a file, when it is stopped halfway through a snapshot
// and tidies up at the next start, and must then be able to take it again. The
// user can read a file like that anyway, so there is nothing to gain by
// planting one.
func (v *vault) accepts(st *syscall.Stat_t) bool {
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return false
	}
	return int(st.Uid) == v.uid || st.Uid == 0 && int(st.Gid) == v.gid && st.Mode&07777 == 0440
}

func (v *vault) sealObject(e *Entry) error {
	big := shard("", "big", e.Hash)
	if _, ok := v.have.Load(big); ok {
		return nil
	}
	err := v.sealFile(shard("", "objects", e.Hash), e.Size)
	if !os.IsNotExist(err) {
		return err
	}
	f, _, e2 := v.open(big)
	if e2 != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<30))
	if err != nil {
		return err
	}
	ps, total, err := decodeParts(b)
	if err != nil {
		return err
	}
	if total != e.Size {
		return errors.New("wrong size: " + big)
	}
	for _, p := range ps {
		if err := v.sealFile(shard("", "parts", p.hash), p.size); err != nil {
			return err
		}
	}
	dst := filepath.Join(v.dst, big)
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	if err := copyTo(bytes.NewReader(b), dst); err != nil {
		return err
	}
	v.have.Store(big, true)
	return nil
}

func (v *vault) sealFile(rel string, size int64) error {
	if _, ok := v.have.Load(rel); ok {
		return nil
	}
	f, st, err := v.open(rel)
	if err != nil {
		return err
	}
	defer f.Close()
	if st.Size != size {
		return errors.New("wrong size: " + rel)
	}
	dst := filepath.Join(v.dst, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	if err := linkFd(f, dst); errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EMLINK) {
		if err := copyTo(f, dst); err != nil { // another disk: keep a real copy
			return err
		}
	} else if err != nil && !os.IsExist(err) {
		return err
	} else {
		// Shared with the user's copy, so make it one they can read, not edit.
		if err := f.Chown(0, v.gid); err != nil && os.Getuid() == 0 {
			return err
		}
		if err := f.Chmod(0440); err != nil {
			return err
		}
	}
	v.have.Store(rel, true)
	return nil
}

func linkFd(f *os.File, dst string) error {
	from, _ := syscall.BytePtrFromString(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	to, err := syscall.BytePtrFromString(dst)
	if err != nil {
		return err
	}
	cwd := -100 // AT_FDCWD
	_, _, no := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(cwd), uintptr(unsafe.Pointer(from)), uintptr(cwd), uintptr(unsafe.Pointer(to)), 0x400, 0)
	runtime.KeepAlive(f)
	if no != 0 {
		return no
	}
	return nil
}

func copyTo(r io.Reader, dst string) error {
	tmp := dst + ".tmp" + randHex(4)
	t, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, err = io.Copy(t, r)
	if e := t.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func (v *vault) seal(name string) error {
	dst := filepath.Join(v.dst, "snaps", name)
	if _, err := os.Stat(dst); err == nil {
		return nil // never replace what is already sealed
	}
	f, _, err := v.open(filepath.Join("snaps", name))
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 2<<30))
	if err != nil {
		return err
	}
	es, err := decode(b)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	work := make(chan *Entry, 64)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range work {
				if err := v.sealObject(e); err != nil {
					mu.Lock()
					first = err
					mu.Unlock()
				}
			}
		}()
	}
	for i := range es {
		if es[i].Kind == kindFile {
			work <- &es[i]
		}
	}
	close(work)
	wg.Wait()
	if first != nil {
		return first
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	return copyTo(bytes.NewReader(b), dst)
}

func (v *vault) journal(name string) error {
	f, st, err := v.open(filepath.Join("steps", name))
	if err != nil {
		return err
	}
	defer f.Close()
	dst := filepath.Join(v.dst, "steps", name)
	if fi, err := os.Stat(dst); err == nil && fi.Size() >= st.Size {
		return nil // journals only grow; a shorter one was started over
	}
	return copyTo(io.LimitReader(f, 1<<30), dst)
}

func (v *vault) handle(c net.Conn) {
	defer c.Close()
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return
	}
	var cred *syscall.Ucred
	raw.Control(func(fd uintptr) {
		cred, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil || cred == nil || int(cred.Uid) != v.uid && cred.Uid != 0 {
		return
	}
	r := bufio.NewReaderSize(c, 4096)
	for {
		c.SetDeadline(time.Now().Add(10 * time.Minute))
		line, err := r.ReadSlice('\n')
		if err != nil {
			return
		}
		op, arg, _ := strings.Cut(strings.TrimSuffix(string(line), "\n"), " ")
		if !v.serve(c, op, arg) {
			return
		}
	}
}

func (v *vault) serve(c net.Conn, op, arg string) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	send := func(p string) error {
		f, err := os.Open(p)
		if err != nil {
			return errors.New("not in the vault")
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		fmt.Fprintf(c, "ok %d\n", fi.Size())
		io.CopyN(c, f, fi.Size())
		return nil
	}
	err := errors.New("bad request")
	done := false
	switch {
	case op == "seal" && snapName.MatchString(arg):
		err = v.seal(arg)
	case op == "journal" && stepName.MatchString(arg):
		err = v.journal(arg)
	case op == "snap" && snapName.MatchString(arg):
		err, done = send(filepath.Join(v.dst, "snaps", arg)), true
	case op == "step" && stepName.MatchString(arg):
		err, done = send(filepath.Join(v.dst, "steps", arg)), true
	case (op == "obj" || op == "big" || op == "part") && objName.MatchString(arg):
		dir := map[string]string{"obj": "objects", "big": "big", "part": "parts"}[op]
		err, done = send(filepath.Join(v.dst, dir, arg[:2], arg[2:])), true
	case op == "takes-parts" && arg == "":
		err = nil
	case op == "list":
		var b strings.Builder
		ps, _ := filepath.Glob(filepath.Join(v.dst, "snaps", "*", "*"))
		for _, p := range ps {
			if n := filepath.Base(filepath.Dir(p)) + "/" + filepath.Base(p); snapName.MatchString(n) {
				b.WriteString(n + "\n")
			}
		}
		ps, _ = filepath.Glob(filepath.Join(v.dst, "steps", "*.jsonl"))
		for _, p := range ps {
			b.WriteString("step:" + filepath.Base(p) + "\n")
		}
		fmt.Fprintf(c, "ok %d\n%s", b.Len(), b.String())
		return true
	}
	if err != nil {
		_, e := fmt.Fprintf(c, "err %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		return e == nil
	}
	if !done {
		io.WriteString(c, "ok 0\n")
	}
	return true
}

const vaultDays = 30

// expire is the only thing that ever deletes from the vault, and nothing the
// user's programs say can trigger it. Ages are when we received the snapshot.
func (v *vault) expire(now time.Time) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	dirs, _ := filepath.Glob(filepath.Join(v.dst, "snaps", "*"))
	live := map[string]bool{}
	for _, d := range dirs {
		des, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		type item struct {
			p string
			t time.Time
		}
		var it []item
		for _, de := range des {
			fi, err := de.Info()
			if err != nil {
				return err
			}
			it = append(it, item{filepath.Join(d, de.Name()), fi.ModTime()})
		}
		sort.Slice(it, func(i, j int) bool { return it[i].t.After(it[j].t) })
		for i, x := range it {
			if i >= 3 && now.Sub(x.t) > vaultDays*day {
				if err := os.Remove(x.p); err != nil {
					return err
				}
				continue
			}
			b, err := os.ReadFile(x.p)
			if err != nil {
				return err
			}
			es, err := decode(b)
			if err != nil {
				continue // half-written by a crash; it protects nothing
			}
			for k := range es {
				if es[k].Kind == kindFile {
					live[shard("", "objects", es[k].Hash)] = true
					live[shard("", "big", es[k].Hash)] = true
				}
			}
		}
	}
	for _, kind := range []string{"objects", "big", "parts"} { // lists before what they list
		err := filepath.WalkDir(filepath.Join(v.dst, kind), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(v.dst, p)
			if err != nil {
				return err
			}
			if !live[rel] {
				v.have.Delete(rel)
				return os.Remove(p)
			}
			if kind == "big" {
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				ps, _, err := decodeParts(b)
				if err != nil { // half-written by a crash, like a snapshot above
					v.have.Delete(rel)
					return os.Remove(p)
				}
				for _, x := range ps {
					live[shard("", "parts", x.hash)] = true
				}
			}
			v.have.Store(rel, true)
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func vaultServe(uid int, src, dst, sock string) error {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return err
	}
	gid, _ := strconv.Atoi(u.Gid)
	v := &vault{uid: uid, gid: gid, src: src, dst: dst}
	for _, d := range []string{"objects", "big", "parts", "snaps", "steps"} {
		if err := os.MkdirAll(filepath.Join(dst, d), 0700); err != nil {
			return err
		}
	}
	if err := os.Chmod(dst, 0700); err != nil { // even if it was there before us
		return err
	}
	if err := v.expire(time.Now()); err != nil {
		return err
	}
	os.Remove(sock)
	old := syscall.Umask(0177)
	l, err := net.Listen("unix", sock)
	syscall.Umask(old)
	if err != nil {
		return err
	}
	if err := os.Chown(sock, uid, gid); err != nil {
		return err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-stop
		l.Close()
	}()
	go func() {
		for range time.Tick(day) {
			if err := v.expire(time.Now()); err != nil {
				fmt.Fprintln(os.Stderr, "expire:", err)
			}
		}
	}()
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go v.handle(c)
	}
}

// sudoVault spells out where oops is: sudo does not look in ~/.local/bin.
func sudoVault(what string) string { return `sudo "` + exePath() + `" vault ` + what }
func vaultInstall() string         { return sudoVault("install") }

// waitForVault returns once the service answers. It tidies up before it starts
// listening, which takes a moment.
func waitForVault(sock string, limit time.Duration) error {
	for end := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
		c, err := net.Dial("unix", sock)
		if err == nil {
			return c.Close()
		}
		if time.Now().After(end) {
			return err
		}
	}
}

const vaultHelp = `The vault keeps saved copies where your own programs, AI agents included,
cannot delete them. It is a small root service and needs installing once:

  %s
      start it now and at every boot; run it again after updating oops
  %s
      stop it (the copies stay in /var/lib/oops)
  oops vault sync
      add snapshots made before it was installed
  oops recover
      rebuild oops's storage after it was wiped

It keeps copies for 30 days and uses no extra space if /var/lib is on the same
disk as your home folder.
`

// vaultSync hands over everything saved before the vault existed.
func vaultSync() (int, error) {
	s, err := openStore(false)
	if err != nil {
		return 0, err
	}
	defer s.close()
	v, err := dialVault()
	if err != nil {
		return 0, fail("not_found", "no vault is running", "install it first: "+vaultInstall())
	}
	defer v.c.Close()
	ms, err := s.snaps()
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	for _, m := range ms {
		if err := v.ask("seal "+rootKey(m.Root)+"/"+m.ID, io.Discard); err == nil {
			n++
		} else if first == nil {
			first = err
		}
	}
	js, _ := filepath.Glob(filepath.Join(s.dir, "steps", "*.jsonl"))
	for _, p := range js {
		if err := v.ask("journal "+filepath.Base(p), io.Discard); err != nil {
			return n, err
		}
	}
	if first != nil {
		return n, fail("error", fmt.Sprintf("%d of %d snapshots could not be added: %v", len(ms)-n, len(ms), first), "the others are in the vault")
	}
	return n, nil
}

const vaultBin = "/usr/local/lib/oops/oops"

func vaultCmd(a []string) error {
	if len(a) == 0 {
		fmt.Printf(vaultHelp, vaultInstall(), sudoVault("uninstall"))
		if vaultPresent() {
			fmt.Println("\nStatus: running")
		} else {
			fmt.Println("\nStatus: not installed")
		}
		return nil
	}
	if a[0] == "serve" && len(a) == 5 {
		uid, err := strconv.Atoi(a[1])
		if err != nil {
			return usage("bad uid")
		}
		return vaultServe(uid, a[2], a[3], a[4])
	}
	if a[0] == "sync" && len(a) == 1 {
		n, err := vaultSync()
		if err == nil {
			fmt.Printf("%d snapshots are in the vault.\n", n)
		}
		return err
	}
	if a[0] != "install" && a[0] != "uninstall" || len(a) != 1 {
		return usage("vault takes install, sync or uninstall")
	}
	uid := os.Getenv("SUDO_UID")
	if os.Getuid() != 0 || uid == "" || uid == "0" {
		return fail("needs_root", "this needs administrator rights", "run it from your own account as: "+sudoVault(a[0]))
	}
	u, err := user.LookupId(uid)
	if err != nil {
		return err
	}
	name := "oops-vault-" + uid + ".service"
	unit := "/etc/systemd/system/" + name
	run := func(c ...string) error {
		out, err := exec.Command(c[0], c[1:]...).CombinedOutput()
		if err != nil {
			return fail("error", strings.Join(c, " ")+": "+strings.TrimSpace(string(out)), "")
		}
		return nil
	}
	if a[0] == "uninstall" {
		if err := run("systemctl", "disable", "--now", name); err != nil {
			return err
		}
		if err := os.Remove(unit); err != nil {
			return err
		}
		fmt.Println("Vault stopped. Its copies are still in /var/lib/oops/" + uid)
		return run("systemctl", "daemon-reload")
	}
	src := filepath.Join(u.HomeDir, ".local", "share", "oops")
	dst := "/var/lib/oops/" + uid
	if strings.ContainsAny(src, " \t\n\"\\%$") {
		return fail("bad_path", "the home folder's name has characters systemd cannot take", "")
	}
	// Root must not run a program the user can rewrite, so install a copy.
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		return err
	}
	defer self.Close()
	if err := os.MkdirAll(filepath.Dir(vaultBin), 0755); err != nil {
		return err
	}
	if err := copyTo(self, vaultBin); err != nil {
		return err
	}
	if err := os.Chmod(vaultBin, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}
	text := fmt.Sprintf(`[Unit]
Description=oops vault for %s

[Service]
ExecStart=%s vault serve %s %s %s /run/oops-vault-%s.sock
Restart=on-failure
NoNewPrivileges=yes
PrivateNetwork=yes
RestrictAddressFamilies=AF_UNIX
CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH
MemoryDenyWriteExecute=yes
Nice=10

[Install]
WantedBy=multi-user.target
`, u.Username, vaultBin, uid, src, dst, uid)
	if err := os.WriteFile(unit, []byte(text), 0644); err != nil {
		return err
	}
	if err := run("systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := run("systemctl", "enable", name); err != nil {
		return err
	}
	if err := run("systemctl", "restart", name); err != nil {
		return err
	}
	if err := waitForVault("/run/oops-vault-"+uid+".sock", time.Minute); err != nil {
		return fail("error", "the vault was installed but is not answering: "+err.Error(), "see what it says with: journalctl -u "+name)
	}
	fmt.Println("Vault running. Everything saved from now on is also kept in " + dst + "\nTo add what you saved earlier, run (without sudo): oops vault sync")
	return nil
}
