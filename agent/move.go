package main

// "Continue on another PC": pack the server here, send it through the website to the
// other PC, check it arrived intact, then mark this copy as the old one.

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const chunkSize = 512 << 10
const window = 8

func randHex(n int) string { b := make([]byte, n); rand.Read(b); return hex.EncodeToString(b) }

type outgoing struct {
	x, srv, to string
	acks       chan int64
	reply      chan Msg
	stop       chan struct{}
}
type incoming struct {
	x, from, key string
	f            *os.File
	h            hash.Hash
	got, size    int64
	sha          string
	meta         Meta
	last         time.Time
}

func (a *Agent) cancelOut(srv string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range a.out {
		if o.srv == srv {
			select {
			case <-o.stop:
			default:
				close(o.stop)
			}
		}
	}
}

func (a *Agent) dropTransfers() {
	a.mu.Lock()
	for _, o := range a.out {
		select {
		case <-o.stop:
		default:
			close(o.stop)
		}
	}
	in := a.in
	a.in = map[string]*incoming{}
	a.mu.Unlock()
	for _, i := range in {
		i.f.Close()
		os.Remove(i.f.Name())
	}
}

func (a *Agent) move(s *Server, to string) error {
	if to == "" || to == a.cfg.ID {
		return errors.New("Pick a different PC.")
	}
	if s.meta.Moved != "" {
		return fmt.Errorf("This is the old copy. The newest one is on %s.", s.meta.Moved)
	}
	if s.info()["status"] == "elsewhere" {
		return errors.New("This server is on in another program. Stop it there first.")
	}
	if err := s.claim("Moving"); err != nil {
		return err
	}
	defer s.setBusy("")
	if s.running() {
		s.setBusy("Moving: saving the world")
		s.stop()
		if !s.wait(120 * time.Second) {
			return errors.New("The server is taking too long to stop, so nothing was moved.")
		}
	}
	s.mu.Lock()
	s.saveMeta()
	meta := s.meta
	s.mu.Unlock()

	s.setBusy("Moving: packing files")
	tmp := filepath.Join(a.cfg.Root, "."+randHex(6)+".zip")
	defer os.Remove(tmp)
	err := zipDir(s.Dir, tmp, func(p string, _ bool) bool {
		top, _, _ := strings.Cut(p, "/")
		return top != "backups" && top != "logs" && top != "cache" && top != "crash-reports" && !strings.HasSuffix(p, "session.lock")
	}, nil)
	if err != nil {
		return fmt.Errorf("Packing the server failed: %v", err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	f.Seek(0, 0)

	o := &outgoing{x: randHex(8), srv: s.Key, to: to, acks: make(chan int64, 1024), reply: make(chan Msg, 8), stop: make(chan struct{})}
	a.mu.Lock()
	a.out[o.x] = o
	a.mu.Unlock()
	defer func() { a.mu.Lock(); delete(a.out, o.x); a.mu.Unlock() }()
	wait := func(d time.Duration, want string) (Msg, error) {
		select {
		case m := <-o.reply:
			if m.T == want {
				return m, nil
			}
			if m.Error != "" {
				return m, errors.New(m.Error)
			}
			return m, errors.New("The other PC went offline. Your server is still safe on this one.")
		case <-o.stop:
			a.toPeer(to, M{"t": "x-cancel", "x": o.x})
			return Msg{}, errors.New("Stopped. Your server is still here and nothing changed.")
		case <-time.After(d):
			a.toPeer(to, M{"t": "x-cancel", "x": o.x})
			return Msg{}, errors.New("The other PC stopped answering. Your server is still safe on this one.")
		}
	}
	if err := a.toPeer(to, M{"t": "x-offer", "x": o.x, "s": s.Key, "size": size, "sha": hex.EncodeToString(h.Sum(nil)), "sid": meta.ID, "rev": meta.Rev}); err != nil {
		return errors.New("This PC is offline.")
	}
	if _, err := wait(30*time.Second, "x-ok"); err != nil {
		return err
	}
	head := append([]byte(to), []byte(o.x)...) // 16 + 16 bytes
	buf := make([]byte, chunkSize)
	var sent, acked int64
	pct := -1
	for {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			if err := a.write(websocket.MessageBinary, append(append([]byte{}, head...), buf[:n]...)); err != nil {
				return errors.New("The connection dropped. Your server is still safe on this PC. Try again.")
			}
			sent += int64(n)
		}
		for sent-acked >= window*chunkSize || (rerr != nil && acked < size) {
			select {
			case v := <-o.acks:
				acked = max(acked, v)
				if p := int(acked * 100 / size); p != pct && (p%2 == 0 || p == 100) {
					pct = p
					s.setBusy(fmt.Sprintf("Moving: %d%%", p))
				}
			case m := <-o.reply:
				if m.Error != "" {
					return errors.New(m.Error)
				}
				return errors.New("The other PC went offline. Your server is still safe on this one.")
			case <-o.stop:
				a.toPeer(to, M{"t": "x-cancel", "x": o.x})
				return errors.New("Stopped. Your server is still here and nothing changed.")
			case <-time.After(90 * time.Second):
				a.toPeer(to, M{"t": "x-cancel", "x": o.x})
				return errors.New("The other PC stopped answering. Your server is still safe on this one.")
			}
		}
		if rerr != nil {
			break
		}
	}
	s.setBusy("Moving: unpacking on the other PC")
	m, err := wait(15*time.Minute, "x-done")
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.meta.Moved = m.Name
	s.saveMeta()
	s.mu.Unlock()
	return nil
}

// peer handles messages from the user's other PCs.
func (a *Agent) peer(from string, m Msg) {
	a.mu.Lock()
	o := a.out[m.X]
	i := a.in[m.X]
	a.mu.Unlock()
	switch m.T {
	case "x-offer":
		if err := a.offer(from, m); err != nil {
			a.toPeer(from, M{"t": "x-no", "x": m.X, "error": err.Error()})
		} else {
			a.toPeer(from, M{"t": "x-ok", "x": m.X})
		}
	case "x-ack":
		if o != nil && o.to == from {
			select {
			case o.acks <- m.N:
			default:
			}
		}
	case "x-ok", "x-no", "x-done", "x-gone":
		if o != nil && o.to == from {
			select {
			case o.reply <- m:
			default:
			}
		}
	case "x-cancel":
		if i != nil && i.from == from {
			a.dropIn(i)
		}
	}
}
func (a *Agent) dropIn(i *incoming) {
	a.mu.Lock()
	delete(a.in, i.x)
	a.mu.Unlock()
	i.f.Close()
	os.Remove(i.f.Name())
}

func validName(n string) bool {
	if n == "" || len(n) > 80 || strings.HasPrefix(n, ".") || strings.HasSuffix(n, ".") || strings.HasSuffix(n, " ") || strings.ContainsAny(n, `/\:*?"<>|`) {
		return false
	}
	for _, c := range n {
		if c < 32 {
			return false
		}
	}
	switch b, _, _ := strings.Cut(strings.ToUpper(n), "."); b {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		return false
	}
	return true
}

func (a *Agent) offer(from string, m Msg) error {
	if !validName(m.S) || len(m.X) != 16 || m.Size <= 0 || m.Sid == "" {
		return errors.New("The other PC couldn't take this server.")
	}
	if free := diskFree(a.cfg.Root); free > 0 && int64(free) < m.Size*5/2+(1<<30) {
		return errors.New("The other PC doesn't have enough free space.")
	}
	a.scan()
	key := m.S
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.in) > 2 {
		return errors.New("The other PC is already receiving servers. Wait for those first.")
	}
	found := false
	for _, s := range a.servers {
		if s.meta.ID == m.Sid {
			if s.running() {
				return errors.New("This server is already on, on the other PC.")
			}
			if s.meta.Moved == "" && s.meta.Rev > m.Rev {
				return errors.New("The other PC already has a newer copy of this server. Start it there instead.")
			}
			key, found = s.Key, true
		}
	}
	if !found { // a different server may already use this name
		for n := 2; ; n++ {
			if _, err := os.Stat(filepath.Join(a.serversDir(), key)); err != nil {
				break
			}
			key = fmt.Sprintf("%s (%d)", m.S, n)
		}
	}
	f, err := os.Create(filepath.Join(a.cfg.Root, ".in-"+randHex(6)+".zip"))
	if err != nil {
		return errors.New("The other PC couldn't save the files.")
	}
	i := &incoming{x: m.X, from: from, key: key, f: f, h: sha256.New(), size: m.Size, sha: m.Sha, meta: Meta{ID: m.Sid, Rev: m.Rev}}
	a.in[m.X] = i
	return nil
}

func (a *Agent) chunk(b []byte) {
	if len(b) < 33 {
		return
	}
	from, x := string(b[:16]), string(b[16:32])
	a.mu.Lock()
	i := a.in[x]
	a.mu.Unlock()
	if i == nil || i.from != from {
		return
	}
	b = b[32:]
	fail := func(t string) {
		a.dropIn(i)
		a.toPeer(from, M{"t": "x-no", "x": x, "error": t + " Your server is still safe on the first PC."})
	}
	if i.got+int64(len(b)) > i.size {
		fail("The files didn't arrive correctly.")
		return
	}
	if _, err := i.f.Write(b); err != nil {
		fail("The other PC couldn't save the files.")
		return
	}
	i.h.Write(b)
	i.got += int64(len(b))
	a.toPeer(from, M{"t": "x-ack", "x": x, "n": i.got})
	if i.got == i.size {
		go func() {
			if hex.EncodeToString(i.h.Sum(nil)) != i.sha {
				fail("The files didn't arrive correctly.")
				return
			}
			if err := a.install(i); err != nil {
				fail("The other PC couldn't unpack the server.")
				return
			}
			a.dropIn(i)
			name, _ := os.Hostname()
			if s := os.Getenv("MCSL_NAME"); s != "" {
				name = s
			}
			a.toPeer(from, M{"t": "x-done", "x": x, "name": name})
			a.pushState()
		}()
	}
}

func (a *Agent) install(i *incoming) error {
	i.f.Close()
	tmp := filepath.Join(a.serversDir(), ".new-"+randHex(6))
	defer os.RemoveAll(tmp)
	if err := unzip(i.f.Name(), tmp); err != nil {
		return err
	}
	b, _ := json.Marshal(i.meta)
	if err := os.WriteFile(filepath.Join(tmp, metaFile), b, 0o644); err != nil {
		return err
	}
	dst := filepath.Join(a.serversDir(), i.key)
	old := ""
	if s := a.server(i.key); s != nil {
		if err := s.claim("Receiving"); err != nil {
			return err
		}
		defer s.setBusy("")
		if s.running() {
			return errors.New("running")
		}
	}
	if _, err := os.Stat(dst); err == nil { // keep the previous copy, never overwrite it
		old = filepath.Join(a.cfg.Root, "old copies", i.key+" "+time.Now().Format("2006-01-02 15-04-05"))
		os.MkdirAll(filepath.Dir(old), 0o755)
		if err := os.Rename(dst, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		if old != "" {
			os.Rename(old, dst)
		}
		return err
	}
	if old != "" { // backups stay with the server
		if _, err := os.Stat(filepath.Join(dst, "backups")); err != nil {
			os.Rename(filepath.Join(old, "backups"), filepath.Join(dst, "backups"))
		}
	}
	a.mu.Lock()
	if s := a.servers[i.key]; s != nil {
		s.mu.Lock()
		s.meta = i.meta
		s.mu.Unlock()
	}
	a.mu.Unlock()
	a.scan()
	return nil
}

func unzip(src, dst string) error {
	z, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer z.Close()
	for _, f := range z.File {
		if !filepath.IsLocal(filepath.FromSlash(f.Name)) || strings.Contains(f.Name, ":") || strings.Contains(f.Name, `\`) {
			return errors.New("bad path")
		}
		p := filepath.Join(dst, filepath.FromSlash(f.Name))
		if strings.HasSuffix(f.Name, "/") {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		os.MkdirAll(filepath.Dir(p), 0o755)
		r, err := f.Open()
		if err != nil {
			return err
		}
		w, err := os.Create(p)
		if err != nil {
			r.Close()
			return err
		}
		_, err = io.Copy(w, r)
		r.Close()
		if e := w.Close(); err == nil {
			err = e
		}
		if err != nil {
			return err
		}
		os.Chtimes(p, f.Modified, f.Modified)
	}
	return nil
}
