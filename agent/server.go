package main

import (
	"archive/zip"
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Meta struct {
	ID    string `json:"id"`
	Rev   int    `json:"rev"`
	Moved string `json:"moved,omitempty"`
}

type Server struct {
	a       *Agent
	Key     string // folder name
	Dir     string
	mu      sync.Mutex
	st      string // stopped starting running stopping
	busy    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	lines   []string
	fresh   []string
	players map[string]bool
	started time.Time
	done    chan struct{}
	want    bool // user wants it running
	crashes []time.Time
	meta    Meta
}

const metaFile = "mcsm-web.json"

func (a *Agent) scan() {
	es, _ := os.ReadDir(a.serversDir())
	seen := map[string]bool{}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range es {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		d := filepath.Join(a.serversDir(), e.Name())
		if _, err := os.Stat(filepath.Join(d, "server.properties")); err != nil {
			if _, err = os.Stat(filepath.Join(d, "servermanager.properties")); err != nil {
				continue
			}
		}
		seen[e.Name()] = true
		if a.servers[e.Name()] == nil {
			s := &Server{a: a, Key: e.Name(), Dir: d, st: "stopped", players: map[string]bool{}}
			if b, err := os.ReadFile(filepath.Join(d, metaFile)); err == nil {
				json.Unmarshal(b, &s.meta)
			}
			a.servers[e.Name()] = s
		}
	}
	for k, s := range a.servers {
		if !seen[k] && !s.running() {
			delete(a.servers, k)
		}
	}
}

func (s *Server) saveMeta() {
	if s.meta.ID == "" {
		s.meta.ID = randHex(16)
	}
	b, _ := json.Marshal(s.meta)
	os.WriteFile(filepath.Join(s.Dir, metaFile), b, 0o644)
}

// --- .properties files ---
func readProps(p string) map[string]string {
	m := map[string]string{}
	b, _ := os.ReadFile(p)
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || l[0] == '#' || l[0] == '!' {
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok {
			m[strings.TrimSpace(k)] = unesc(strings.TrimSpace(v))
		}
	}
	return m
}
func unesc(s string) string {
	var b strings.Builder
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if r[i] != '\\' || i+1 >= len(r) {
			b.WriteRune(r[i])
			continue
		}
		i++
		switch r[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'u':
			if i+4 < len(r) {
				if n, err := strconv.ParseUint(string(r[i+1:i+5]), 16, 16); err == nil {
					b.WriteRune(rune(n))
					i += 4
				}
			}
		default:
			b.WriteRune(r[i])
		}
	}
	return b.String()
}
func esc(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
		case c > 126 && c < 0x10000:
			fmt.Fprintf(&b, `\u%04X`, c)
		case c >= 0x10000:
			c -= 0x10000
			fmt.Fprintf(&b, `\u%04X\u%04X`, 0xD800+(c>>10), 0xDC00+(c&0x3ff))
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}
func writeProps(p string, set map[string]string) error {
	b, _ := os.ReadFile(p)
	left := map[string]string{}
	for k, v := range set {
		left[k] = v
	}
	out := []string{}
	for _, l := range strings.Split(strings.TrimRight(string(b), "\r\n"), "\n") {
		l = strings.TrimRight(l, "\r")
		if k, _, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
			if v, hit := left[strings.TrimSpace(k)]; hit {
				l = strings.TrimSpace(k) + "=" + esc(v)
				delete(left, strings.TrimSpace(k))
			}
		}
		if l != "" {
			out = append(out, l)
		}
	}
	ks := []string{}
	for k := range left {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		out = append(out, k+"="+esc(left[k]))
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(out, "\n")+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (s *Server) sm() map[string]string {
	return readProps(filepath.Join(s.Dir, "servermanager.properties"))
}
func (s *Server) sp() map[string]string { return readProps(filepath.Join(s.Dir, "server.properties")) }
func atoi(v string, d int) int {
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	return d
}
func (s *Server) maxRAM() int { return atoi(s.sm()["maxRam"], 2048) }
func (s *Server) port() int   { return atoi(s.sp()["server-port"], 25565) }

var jarVer = regexp.MustCompile(`(\d+\.\d+(?:\.\d+)?)`)

// jar picks the configured server file, or the newest one if that file is gone.
func (s *Server) jar() string {
	if j := filepath.Base(s.sm()["jar"]); j != "." && j != "" {
		if _, err := os.Stat(filepath.Join(s.Dir, j)); err == nil && strings.HasSuffix(j, ".jar") {
			return j
		}
	}
	es, _ := os.ReadDir(s.Dir)
	best, bt := "", time.Time{}
	for _, e := range es {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasSuffix(n, ".jar") || strings.Contains(n, "installer") {
			continue
		}
		if i, err := e.Info(); err == nil && i.ModTime().After(bt) {
			best, bt = e.Name(), i.ModTime()
		}
	}
	return best
}
func (s *Server) version() string {
	if m := jarVer.FindString(strings.TrimSuffix(s.jar(), ".jar")); m != "" && s.sm()["type"] != "fabric" {
		return m
	}
	return s.sm()["mcVersion"]
}

func listening(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 250*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func (s *Server) info() M {
	sm, sp := s.sm(), s.sp()
	port := s.port()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	if st == "stopped" && s.busy == "" && listening(port) {
		st = "elsewhere" // another program (or the desktop app) already uses this port
	}
	name := sm["name"]
	if name == "" {
		name = s.Key
	}
	pl := []string{}
	for p := range s.players {
		pl = append(pl, p)
	}
	sort.Strings(pl)
	up := int64(0)
	if s.st != "stopped" {
		up = int64(time.Since(s.started).Seconds())
	}
	ty := sm["type"]
	if ty == "" {
		ty, _, _ = strings.Cut(s.jar(), "-")
	}
	return M{"s": s.Key, "sid": s.meta.ID, "rev": s.meta.Rev, "moved": s.meta.Moved, "name": name, "type": ty, "version": s.version(), "port": port, "ram": atoi(sm["maxRam"], 2048),
		"status": st, "busy": s.busy, "players": pl, "max": atoi(sp["max-players"], 20), "motd": sp["motd"], "up": up}
}
func (s *Server) running() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.st != "stopped" }
func (s *Server) set(st string) {
	s.mu.Lock()
	s.st = st
	s.mu.Unlock()
	s.a.pushState()
}
func (s *Server) setBusy(b string) { s.mu.Lock(); s.busy = b; s.mu.Unlock(); s.a.pushState() }

// claim marks the server busy, so two jobs can't touch its files at once.
func (s *Server) claim(b string) error {
	s.mu.Lock()
	if s.busy != "" {
		b2 := s.busy
		s.mu.Unlock()
		return fmt.Errorf("%s is busy: %s. Wait for that to finish.", s.Key, b2)
	}
	s.busy = b
	s.mu.Unlock()
	s.a.pushState()
	return nil
}

var ipRe = regexp.MustCompile(`/?\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b|/\[[0-9a-fA-F:]+\](?::\d+)?`)
var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[a-zA-Z]|\x1b[=>]")
var joinRe = regexp.MustCompile(`: (\S{1,32}) joined the game`)
var leftRe = regexp.MustCompile(`: (\S{1,32}) left the game`)

func (s *Server) log(l string) {
	l = strings.TrimRight(ansi.ReplaceAllString(l, ""), "\r\n")
	l = ipRe.ReplaceAllString(l, "[hidden]")
	if len(l) > 2000 {
		l = l[:2000]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, l)
	if len(s.lines) > 500 {
		s.lines = append([]string{}, s.lines[len(s.lines)-400:]...)
	}
	s.fresh = append(s.fresh, l)
	if len(s.fresh) > 400 {
		s.fresh = s.fresh[len(s.fresh)-400:]
	}
}
func (s *Server) tail() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := max(0, len(s.lines)-300)
	return append([]string{}, s.lines[n:]...)
}
func (s *Server) drain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.fresh
	s.fresh = nil
	return l
}

func (s *Server) args(ram int) ([]string, error) {
	out := []string{"-Xms" + strconv.Itoa(min(1024, ram)) + "M", "-Xmx" + strconv.Itoa(ram) + "M"}
	out = append(out, strings.Fields(s.sm()["extraArgs"])...)
	argsFile := "unix_args.txt"
	if runtime.GOOS == "windows" {
		argsFile = "win_args.txt"
	}
	for _, g := range []string{"libraries/net/neoforged/neoforge/*/", "libraries/net/minecraftforge/forge/*/"} {
		if f, _ := filepath.Glob(filepath.Join(s.Dir, filepath.FromSlash(g)+argsFile)); len(f) > 0 {
			r, _ := filepath.Rel(s.Dir, f[len(f)-1])
			return append(out, "@"+r, "nogui"), nil
		}
	}
	j := s.jar()
	if j == "" {
		return nil, errors.New("The server file (.jar) is missing from this server's folder.")
	}
	return append(out, "-jar", j, "nogui"), nil
}

func (s *Server) start(force bool) error {
	s.mu.Lock()
	if s.st != "stopped" {
		s.mu.Unlock()
		return errors.New(s.Key + " is already on.")
	}
	if s.meta.Moved != "" && !force {
		m := s.meta.Moved
		s.mu.Unlock()
		return fmt.Errorf("This is the old copy. The newest one is on %s.", m)
	}
	s.mu.Unlock()
	if b, _ := os.ReadFile(filepath.Join(s.Dir, "eula.txt")); !regexp.MustCompile(`(?mi)^\s*eula\s*=\s*true`).Match(b) {
		return errors.New("Start this server once in the MC Server Manager app and accept the Minecraft EULA first.")
	}
	port := s.port()
	if listening(port) {
		return fmt.Errorf("Port %d is already in use on this PC. The server may already be on in the MC Server Manager app, or another server uses the same port.", port)
	}
	ram := s.maxRAM()
	if total, free := memory(); total > 0 && ram > total {
		return fmt.Errorf("This server is set to %d MB of memory, but this PC only has %d MB. Lower it in Settings.", ram, total)
	} else if free > 0 && free < 700 {
		return errors.New("This PC is almost out of memory. Close some programs first.")
	}
	if err := s.claim("Getting ready"); err != nil {
		return err
	}
	defer s.setBusy("")
	args, err := s.args(ram)
	if err != nil {
		return err
	}
	java, err := s.a.java(s.version(), s.sm()["java"], s.log)
	if err != nil {
		return err
	}
	cmd := exec.Command(java, args...)
	cmd.Dir = s.Dir
	hideWindow(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Java couldn't start: %v", err)
	}
	s.mu.Lock()
	s.cmd, s.stdin, s.st, s.started, s.want = cmd, in, "starting", time.Now(), true
	s.players, s.lines, s.done = map[string]bool{}, nil, make(chan struct{})
	s.meta.Moved = ""
	s.meta.Rev++
	s.saveMeta()
	s.mu.Unlock()
	s.a.pushState()
	go s.read(pr)
	go func() {
		err := cmd.Wait()
		pw.Close()
		s.exited(err)
	}()
	return nil
}

func (s *Server) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		l, err := br.ReadString('\n')
		if l != "" {
			s.log(l)
			if strings.Contains(l, "]: Done (") || strings.Contains(l, ": Done (") {
				s.mu.Lock()
				ok := s.st == "starting"
				s.mu.Unlock()
				if ok {
					s.set("running")
				}
			} else if m := joinRe.FindStringSubmatch(l); m != nil {
				s.mu.Lock()
				s.players[m[1]] = true
				s.mu.Unlock()
				s.a.pushState()
			} else if m := leftRe.FindStringSubmatch(l); m != nil {
				s.mu.Lock()
				delete(s.players, m[1])
				s.mu.Unlock()
				s.a.pushState()
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) exited(err error) {
	s.mu.Lock()
	want := s.want
	s.st, s.cmd, s.stdin, s.want = "stopped", nil, nil, false
	s.players = map[string]bool{}
	now := time.Now()
	keep := []time.Time{}
	for _, t := range s.crashes {
		if now.Sub(t) < 10*time.Minute {
			keep = append(keep, t)
		}
	}
	s.crashes = keep
	crashed := want && err != nil
	if crashed {
		s.crashes = append(s.crashes, now)
	}
	n := len(s.crashes)
	close(s.done)
	s.mu.Unlock()
	if crashed {
		s.log("[MC Server Link] The server stopped by itself.")
	}
	s.a.pushState()
	if crashed && n <= 3 && s.sm()["autoRestart"] == "true" && !s.a.stopping() {
		s.log("[MC Server Link] Starting it again in 10 seconds...")
		go func() {
			s.a.sleep(10 * time.Second)
			if !s.a.stopping() && !s.running() {
				if e := s.start(false); e != nil {
					s.log("[MC Server Link] " + e.Error())
				}
			}
		}()
	}
}

func (s *Server) command(l string) error {
	l = strings.TrimPrefix(strings.TrimSpace(strings.NewReplacer("\n", " ", "\r", " ").Replace(l)), "/")
	s.mu.Lock()
	in := s.stdin
	s.mu.Unlock()
	if in == nil {
		return errors.New("The server is off.")
	}
	if l == "" {
		return nil
	}
	if l == "stop" {
		return s.stop()
	}
	s.log("> " + l)
	_, err := io.WriteString(in, l+"\n")
	return err
}
func (s *Server) stop() error {
	s.mu.Lock()
	if s.st == "stopped" {
		s.mu.Unlock()
		return errors.New(s.Key + " is already off.")
	}
	s.want, s.st = false, "stopping"
	in := s.stdin
	s.mu.Unlock()
	s.a.pushState()
	io.WriteString(in, "stop\n")
	return nil
}
func (s *Server) kill() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd == nil {
		return errors.New(s.Key + " is already off.")
	}
	s.want = false
	return s.cmd.Process.Kill()
}
func (s *Server) wait(d time.Duration) bool {
	s.mu.Lock()
	c, st := s.done, s.st
	s.mu.Unlock()
	if st == "stopped" || c == nil {
		return true
	}
	select {
	case <-c:
		return true
	case <-time.After(d):
		return false
	}
}
func (s *Server) restart() error {
	if s.running() {
		if err := s.stop(); err != nil {
			return err
		}
		if !s.wait(120 * time.Second) {
			return errors.New("The server is taking too long to stop. Use Force stop if it's stuck.")
		}
	}
	return s.start(false)
}

var editKeys = []string{"motd", "max-players", "difficulty", "gamemode", "pvp", "white-list", "online-mode", "allow-flight", "view-distance", "simulation-distance", "spawn-protection", "server-port", "hardcore", "enable-command-block"}

func (s *Server) editable() map[string]string {
	p, out := s.sp(), map[string]string{}
	for _, k := range editKeys {
		if v, ok := p[k]; ok {
			out[k] = v
		}
	}
	return out
}
func (s *Server) setProps(set map[string]string, ram int) error {
	ok := map[string]string{}
	for _, k := range editKeys {
		if v, has := set[k]; has {
			ok[k] = v
		}
	}
	if v, has := ok["server-port"]; has {
		if n, err := strconv.Atoi(v); err != nil || n < 1024 || n > 65535 {
			return errors.New("Pick a port from 1024 to 65535.")
		}
	}
	for _, k := range []string{"max-players", "view-distance", "simulation-distance", "spawn-protection"} {
		if v, has := ok[k]; has {
			if n, err := strconv.Atoi(v); err != nil || n < 0 || n > 100000 {
				return fmt.Errorf("%s has to be a number.", k)
			}
		}
	}
	if s.running() && len(ok) > 0 {
		return errors.New("Stop the server before changing settings. It would overwrite them.")
	}
	if err := writeProps(filepath.Join(s.Dir, "server.properties"), ok); err != nil {
		return err
	}
	if ram > 0 {
		if total, _ := memory(); ram < 512 || (total > 0 && ram > total) {
			return errors.New("Pick at least 512 MB, and no more than this PC has.")
		}
		if err := writeProps(filepath.Join(s.Dir, "servermanager.properties"), map[string]string{"maxRam": strconv.Itoa(ram)}); err != nil {
			return err
		}
	}
	s.a.pushState()
	return nil
}

// zipDir packs a folder. keep decides which paths (slash-separated, relative) go in.
func zipDir(dir, dst string, keep func(string, bool) bool, progress func(int64)) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	var total int64
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if !keep(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		i, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			_, err = zw.Create(rel + "/")
			return err
		}
		if !i.Mode().IsRegular() {
			return nil
		}
		h, _ := zip.FileInfoHeader(i)
		h.Name = rel
		h.Method = zip.Deflate
		if strings.HasSuffix(rel, ".jar") || strings.HasSuffix(rel, ".mca") || strings.HasSuffix(rel, ".zip") {
			h.Method = zip.Store
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		r, err := os.Open(p)
		if err != nil {
			return err
		}
		defer r.Close()
		n, err := io.Copy(w, r)
		total += n
		if progress != nil {
			progress(total)
		}
		return err
	})
	if e := zw.Close(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(dst)
	}
	return err
}

func (s *Server) backup() (string, error) {
	if err := s.claim("Backing up"); err != nil {
		return "", err
	}
	defer s.setBusy("")
	if s.running() {
		s.command("save-off")
		s.command("save-all flush")
		time.Sleep(5 * time.Second)
		defer s.command("save-on")
	}
	os.MkdirAll(filepath.Join(s.Dir, "backups"), 0o755)
	name := "backup_" + time.Now().Format("2006-01-02_15-04-05") + ".zip"
	err := zipDir(s.Dir, filepath.Join(s.Dir, "backups", name), func(p string, dir bool) bool {
		top, _, _ := strings.Cut(p, "/")
		if top == "backups" || top == "logs" || top == "cache" || top == "libraries" || top == "versions" || top == "crash-reports" {
			return false
		}
		return !strings.HasSuffix(p, "session.lock") && !(dir == false && strings.HasSuffix(p, ".jar") && !strings.Contains(p, "/"))
	}, nil)
	if err != nil {
		return "", fmt.Errorf("The backup failed: %v", err)
	}
	return name, nil
}
