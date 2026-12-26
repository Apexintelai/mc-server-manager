// MC Server Link: runs this PC's Minecraft servers and connects them to the
// MC Server Manager website. It only makes outgoing connections, so no ports are opened.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const version = "1.0.0"

var site = "https://manager.blackoutsmp.xyz" // MCSL_SITE overrides it for testing

type Config struct {
	Token string `json:"token"`
	ID    string `json:"id"`
	User  string `json:"user"`
	Root  string `json:"root"`
}

type M = map[string]any

type Agent struct {
	mu      sync.Mutex
	cfg     Config
	cfgPath string
	conn    *websocket.Conn
	sendMu  sync.Mutex
	servers map[string]*Server
	watch   map[string]watcher
	in      map[string]*incoming
	out     map[string]*outgoing
	quit    chan struct{}
	status  func(string)
}
type watcher struct {
	srv   string
	until time.Time
}

func main() {
	if s := os.Getenv("MCSL_SITE"); s != "" {
		site = s
	}
	lockAddr := "127.0.0.1:47625"
	if s := os.Getenv("MCSL_LOCK"); s != "" {
		lockAddr = s
	}
	ln, err := net.Listen("tcp", lockAddr)
	if err != nil { // already running: just show the website
		openURL(site)
		return
	}
	defer ln.Close()
	a := &Agent{servers: map[string]*Server{}, watch: map[string]watcher{}, in: map[string]*incoming{}, out: map[string]*outgoing{}, quit: make(chan struct{}), status: func(string) {}}
	a.load()
	runUI(a)
}

func (a *Agent) load() {
	dir, _ := os.UserConfigDir()
	if s := os.Getenv("MCSL_HOME"); s != "" {
		dir = s
	}
	dir = filepath.Join(dir, "MC Server Link")
	os.MkdirAll(dir, 0o700)
	a.cfgPath = filepath.Join(dir, "config.json")
	if b, err := os.ReadFile(a.cfgPath); err == nil {
		json.Unmarshal(b, &a.cfg)
	}
	if a.cfg.Root == "" {
		h, _ := os.UserHomeDir()
		if s := os.Getenv("MCSL_HOME"); s != "" {
			h = s
		}
		a.cfg.Root = filepath.Join(h, "MCServerManager") // the same folder the desktop app uses
	}
	os.MkdirAll(a.serversDir(), 0o755)
}
func (a *Agent) serversDir() string { return filepath.Join(a.cfg.Root, "servers") }
func (a *Agent) save() {
	b, _ := json.MarshalIndent(a.cfg, "", " ")
	os.WriteFile(a.cfgPath, b, 0o600)
}

func post(path string, body any, out any) error {
	b, _ := json.Marshal(body)
	c := http.Client{Timeout: 20 * time.Second}
	r, err := c.Post(site+path, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer r.Body.Close()
	d, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if r.StatusCode != 200 {
		return fmt.Errorf("website answered %d", r.StatusCode)
	}
	return json.Unmarshal(d, out)
}

func (a *Agent) link() {
	name, _ := os.Hostname()
	if s := os.Getenv("MCSL_NAME"); s != "" {
		name = s
	}
	for !a.stopping() {
		var l struct{ Code, Secret string }
		if err := post("/api/link/start", M{"name": name}, &l); err != nil {
			a.status("Can't reach the website. Trying again...")
			a.sleep(15 * time.Second)
			continue
		}
		a.status("Link code: " + l.Code)
		fmt.Println("CODE", l.Code)
		openURL(site + "/?link=" + url.QueryEscape(l.Code))
		for !a.stopping() {
			a.sleep(3 * time.Second)
			var r struct {
				Token, ID, User  string
				Waiting, Expired bool
			}
			if post("/api/link/poll", M{"secret": l.Secret}, &r) != nil || r.Waiting {
				continue
			}
			if r.Expired {
				break
			}
			a.cfg.Token, a.cfg.ID, a.cfg.User = r.Token, r.ID, r.User
			a.save()
			return
		}
	}
}
func (a *Agent) stopping() bool {
	select {
	case <-a.quit:
		return true
	default:
		return false
	}
}
func (a *Agent) sleep(d time.Duration) {
	select {
	case <-a.quit:
	case <-time.After(d):
	}
}

func (a *Agent) run() {
	go a.ticker()
	wait := 2 * time.Second
	for !a.stopping() {
		if a.cfg.Token == "" {
			a.link()
			continue
		}
		start := time.Now()
		err := a.session()
		if errors.Is(err, errUnlinked) {
			a.cfg.Token, a.cfg.ID, a.cfg.User = "", "", ""
			a.save()
			a.status("Unlinked")
			// Don't pop the browser open again by itself: wait for the user.
			<-a.quit
			return
		}
		if time.Since(start) > time.Minute {
			wait = 2 * time.Second
		}
		a.status("Offline. Reconnecting...")
		a.sleep(wait)
		if wait < time.Minute {
			wait *= 2
		}
	}
}

var errUnlinked = errors.New("unlinked")

func (a *Agent) session() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, res, err := websocket.Dial(ctx, strings.Replace(site, "http", "ws", 1)+"/agent", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + a.cfg.Token}}})
	if err != nil {
		if res != nil && res.StatusCode == 401 {
			return errUnlinked
		}
		return err
	}
	c.SetReadLimit(4 << 20)
	a.mu.Lock()
	a.conn = c
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.conn = nil
		a.mu.Unlock()
		c.CloseNow()
		a.dropTransfers()
	}()
	a.status("Online as " + a.cfg.User)
	fmt.Println("ONLINE")
	last := time.Now()
	var lm sync.Mutex
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.quit:
				c.Close(websocket.StatusNormalClosure, "bye")
				return
			case <-t.C:
				lm.Lock()
				dead := time.Since(last) > 80*time.Second
				lm.Unlock()
				if dead {
					c.CloseNow()
					return
				}
				a.write(websocket.MessageText, []byte("ping"))
			}
		}
	}()
	for {
		typ, b, err := c.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == 4003 {
				return errUnlinked
			}
			return err
		}
		lm.Lock()
		last = time.Now()
		lm.Unlock()
		if typ == websocket.MessageBinary {
			a.chunk(b)
			continue
		}
		if string(b) == "pong" {
			continue
		}
		var d struct {
			Cid, From string
			M         json.RawMessage
		}
		if json.Unmarshal(b, &d) != nil {
			continue
		}
		var m Msg
		if json.Unmarshal(d.M, &m) != nil {
			continue
		}
		if d.From != "" {
			a.peer(d.From, m)
		} else {
			go a.handle(d.Cid, m)
		}
	}
}

func (a *Agent) write(t websocket.MessageType, b []byte) error {
	a.mu.Lock()
	c := a.conn
	a.mu.Unlock()
	if c == nil {
		return errors.New("offline")
	}
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return c.Write(ctx, t, b)
}
func (a *Agent) send(v M) error { b, _ := json.Marshal(v); return a.write(websocket.MessageText, b) }
func (a *Agent) toPeer(dev string, m M) error {
	return a.send(M{"to": dev, "m": m})
}

type Msg struct {
	T, S, ID, Line, To, Type, Version, Name, X, Sha, Error, Sid string
	RAM, Port, Rev                                              int
	Size, N                                                     int64
	Force, Eula                                                 bool
	Props                                                       map[string]string
}

func (a *Agent) handle(cid string, m Msg) {
	defer func() {
		if r := recover(); r != nil {
			a.send(M{"cid": cid, "m": M{"t": "result", "id": m.ID, "error": "That didn't work. Try again."}})
		}
	}()
	reply := func(v M) { a.send(M{"cid": cid, "m": v}) }
	done := func(err error, ok string) {
		if err != nil {
			reply(M{"t": "result", "id": m.ID, "error": err.Error()})
		} else {
			reply(M{"t": "result", "id": m.ID, "ok": ok})
		}
	}
	switch m.T {
	case "sync":
		a.scan()
		reply(a.state())
		return
	case "versions":
		v, err := versions(m.Type)
		reply(M{"t": "versions", "id": m.ID, "type": m.Type, "list": v, "error": errText(err)})
		return
	case "create":
		done(a.create(m), "Server created")
		return
	}
	s := a.server(m.S)
	if s == nil {
		done(errors.New("That server isn't on this PC any more."), "")
		return
	}
	switch m.T {
	case "watch":
		a.mu.Lock()
		a.watch[cid] = watcher{s.Key, time.Now().Add(45 * time.Second)}
		a.mu.Unlock()
		if m.N == 0 {
			reply(M{"t": "log", "s": s.Key, "lines": s.tail()})
		}
	case "start":
		done(s.start(m.Force), "Starting "+s.Key)
	case "stop":
		done(s.stop(), "Stopping "+s.Key)
	case "kill":
		done(s.kill(), "Force stopped "+s.Key)
	case "restart":
		done(s.restart(), "Restarting "+s.Key)
	case "cmd":
		done(s.command(m.Line), "")
	case "backup":
		f, err := s.backup()
		done(err, "Backup saved: "+f)
	case "props":
		reply(M{"t": "props", "id": m.ID, "s": s.Key, "props": s.editable(), "ram": s.maxRAM()})
	case "setprops":
		done(s.setProps(m.Props, m.RAM), "Saved. Changes apply the next time it starts.")
	case "move":
		done(a.move(s, m.To), "")
	case "cancel":
		a.cancelOut(s.Key)
		done(nil, "Cancelled")
	}
}
func errText(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

func (a *Agent) state() M {
	a.mu.Lock()
	list := make([]*Server, 0, len(a.servers))
	for _, s := range a.servers {
		list = append(list, s)
	}
	a.mu.Unlock()
	out := []M{}
	for _, s := range list {
		out = append(out, s.info())
	}
	total, free := memory()
	return M{"t": "state", "servers": out, "pc": M{"os": runtime.GOOS, "ram": total, "free": free, "disk": diskFree(a.cfg.Root) >> 20, "v": version}}
}
func (a *Agent) pushState() { a.send(M{"m": a.state()}) }

// Live console lines go only to browsers that are looking at that server.
func (a *Agent) broadcast(srv string, v M) {
	a.mu.Lock()
	ids := []string{}
	for c, w := range a.watch {
		if time.Now().After(w.until) {
			delete(a.watch, c)
		} else if w.srv == srv {
			ids = append(ids, c)
		}
	}
	a.mu.Unlock()
	for _, c := range ids {
		a.send(M{"cid": c, "m": v})
	}
}
func (a *Agent) ticker() {
	for !a.stopping() {
		a.sleep(400 * time.Millisecond)
		a.mu.Lock()
		list := make([]*Server, 0, len(a.servers))
		for _, s := range a.servers {
			list = append(list, s)
		}
		a.mu.Unlock()
		busy := false
		for _, s := range list {
			if l := s.drain(); len(l) > 0 {
				a.broadcast(s.Key, M{"t": "lines", "s": s.Key, "lines": l})
			}
			busy = busy || s.running()
		}
		keepAwake(busy)
	}
}
func (a *Agent) server(k string) *Server { a.mu.Lock(); defer a.mu.Unlock(); return a.servers[k] }

func (a *Agent) shutdown() {
	a.mu.Lock()
	list := []*Server{}
	for _, s := range a.servers {
		if s.running() {
			list = append(list, s)
		}
	}
	a.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range list {
		wg.Add(1)
		go func() { defer wg.Done(); s.stop(); s.wait(90 * time.Second) }()
	}
	wg.Wait()
	select {
	case <-a.quit:
	default:
		close(a.quit)
	}
	time.Sleep(300 * time.Millisecond)
}
