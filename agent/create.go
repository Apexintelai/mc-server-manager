package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var web = http.Client{Timeout: 15 * time.Minute}

func get(u string) (*http.Response, error) {
	r, _ := http.NewRequest("GET", u, nil)
	r.Header.Set("User-Agent", "MCServerLink/"+version+" ("+site+")")
	res, err := web.Do(r)
	if err != nil {
		return nil, errors.New("Couldn't reach the download site. Check the internet on this PC.")
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("The download site answered with error %d. Try again later.", res.StatusCode)
	}
	return res, nil
}
func getJSON(u string, v any) error {
	r, err := get(u)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, 20<<20)).Decode(v)
}
func download(u, dst string, h hash.Hash, sum string) error {
	r, err := get(u)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	f, err := os.Create(dst + ".part")
	if err != nil {
		return err
	}
	var w io.Writer = f
	if h != nil {
		w = io.MultiWriter(f, h)
	}
	_, err = io.Copy(w, r.Body)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && h != nil && sum != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), sum) {
		err = errors.New("The download was damaged. Try again.")
	}
	if err != nil {
		os.Remove(dst + ".part")
		return err
	}
	return os.Rename(dst+".part", dst)
}

var release = regexp.MustCompile(`^\d+\.\d+(\.\d+)?$`)

// only versions this program can pick the right Java for (1.20.5 and newer)
func supported(v string) bool {
	if !release.MatchString(v) {
		return false
	}
	p := strings.Split(v+".0", ".")
	a, _ := strconv.Atoi(p[0])
	b, _ := strconv.Atoi(p[1])
	c, _ := strconv.Atoi(p[2])
	return a > 1 || b > 20 || (b == 20 && c >= 5)
}

type mojang struct {
	Versions []struct{ ID, Type, URL string }
}

func versions(ty string) ([]string, error) {
	out := []string{}
	if ty == "paper" {
		var p struct {
			Versions json.RawMessage
		}
		if err := getJSON("https://fill.papermc.io/v3/projects/paper", &p); err != nil {
			return nil, err
		}
		// keep the site's order (newest first), which a Go map would lose
		for _, m := range regexp.MustCompile(`"([^"]+)"(\s*:)?`).FindAllStringSubmatch(string(p.Versions), -1) {
			if m[2] == "" && supported(m[1]) {
				out = append(out, m[1])
			}
		}
		return out, nil
	}
	var m mojang
	if err := getJSON("https://piston-meta.mojang.com/mc/game/version_manifest_v2.json", &m); err != nil {
		return nil, err
	}
	for _, v := range m.Versions {
		if v.Type == "release" && supported(v.ID) {
			out = append(out, v.ID)
		}
	}
	return out, nil
}

var createMu sync.Mutex

func (a *Agent) create(m Msg) (err error) {
	createMu.Lock()
	defer createMu.Unlock()
	name := strings.TrimSpace(m.Name)
	if !validName(name) || len(name) > 40 {
		return errors.New(`Pick a shorter name without any of these: / \ : * ? " < > |`)
	}
	if !m.Eula {
		return errors.New("You need to accept the Minecraft EULA first.")
	}
	if !supported(m.Version) {
		return errors.New("Pick a version from the list.")
	}
	if total, _ := memory(); m.RAM < 512 || (total > 0 && m.RAM > total) {
		return errors.New("Pick at least 512 MB, and no more than this PC has.")
	}
	dir := filepath.Join(a.serversDir(), name)
	if _, e := os.Stat(dir); e == nil {
		return errors.New("This PC already has a server with that name.")
	}
	tmp := filepath.Join(a.serversDir(), ".new-"+randHex(6))
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	jar := ""
	switch m.Type {
	case "paper":
		var b struct {
			Downloads map[string]struct {
				Name, URL string
				Checksums struct{ Sha256 string }
			}
		}
		if err := getJSON("https://fill.papermc.io/v3/projects/paper/versions/"+m.Version+"/builds/latest", &b); err != nil {
			return err
		}
		d := b.Downloads["server:default"]
		if u, e := url.Parse(d.URL); e != nil || u.Scheme != "https" || filepath.Base(d.Name) != d.Name || !strings.HasSuffix(d.Name, ".jar") {
			return errors.New("Paper has no download for that version yet.")
		}
		jar = d.Name
		if err := download(d.URL, filepath.Join(tmp, jar), sha256.New(), d.Checksums.Sha256); err != nil {
			return err
		}
	case "vanilla":
		var mf mojang
		if err := getJSON("https://piston-meta.mojang.com/mc/game/version_manifest_v2.json", &mf); err != nil {
			return err
		}
		for _, v := range mf.Versions {
			if v.ID != m.Version {
				continue
			}
			var d struct {
				Downloads struct{ Server struct{ URL, Sha1 string } }
			}
			if err := getJSON(v.URL, &d); err != nil {
				return err
			}
			jar = "minecraft_server-" + m.Version + ".jar"
			if err := download(d.Downloads.Server.URL, filepath.Join(tmp, jar), sha1.New(), d.Downloads.Server.Sha1); err != nil {
				return err
			}
		}
		if jar == "" {
			return errors.New("Pick a version from the list.")
		}
	default:
		return errors.New("Pick Paper or Vanilla.")
	}
	port := a.freePort()
	os.WriteFile(filepath.Join(tmp, "eula.txt"), []byte("eula=true\n"), 0o644)
	writeProps(filepath.Join(tmp, "server.properties"), map[string]string{"server-port": strconv.Itoa(port), "query.port": strconv.Itoa(port), "motd": name, "max-players": "20", "difficulty": "normal", "gamemode": "survival", "online-mode": "true", "white-list": "false", "allow-flight": "false", "view-distance": "10", "simulation-distance": "10", "spawn-protection": "16"})
	writeProps(filepath.Join(tmp, "servermanager.properties"), map[string]string{"name": name, "type": m.Type, "mcVersion": m.Version, "jar": jar, "maxRam": strconv.Itoa(m.RAM), "minRam": strconv.Itoa(min(1024, m.RAM)), "nogui": "true", "autoRestart": "true"})
	b, _ := json.Marshal(Meta{ID: randHex(16)})
	os.WriteFile(filepath.Join(tmp, metaFile), b, 0o644)
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	a.scan()
	a.pushState()
	return nil
}
func (a *Agent) freePort() int {
	used := map[int]bool{}
	a.mu.Lock()
	for _, s := range a.servers {
		used[s.port()] = true
	}
	a.mu.Unlock()
	for p := 25565; ; p++ {
		if p != 25575 && !used[p] && !listening(p) {
			return p
		}
	}
}

// --- Java ---
func javaFor(v string) int {
	p := strings.Split(v+".0.0", ".")
	a, _ := strconv.Atoi(p[0])
	b, _ := strconv.Atoi(p[1])
	c, _ := strconv.Atoi(p[2])
	switch {
	case a == 0 || a >= 26:
		return 25
	case b > 20 || (b == 20 && c >= 5):
		return 21
	case b >= 17:
		return 17
	default:
		return 8
	}
}
func javaMajor(exe string) int {
	c := exec.Command(exe, "-version")
	hideWindow(c)
	b, err := c.CombinedOutput()
	if err != nil {
		return 0
	}
	m := regexp.MustCompile(`version "(?:1\.)?(\d+)`).FindSubmatch(b)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n
}

var javaMu sync.Mutex

func (a *Agent) java(mc, conf string, log func(string)) (string, error) {
	javaMu.Lock()
	defer javaMu.Unlock()
	need := javaFor(mc)
	exe, osn := "java", "linux"
	if runtime.GOOS == "windows" {
		exe, osn = "java.exe", "windows"
	}
	fits := func(p string) bool { n := javaMajor(p); return n == need || (need >= 17 && n > need) }
	if conf != "" && fits(conf) {
		return conf, nil
	}
	rt := filepath.Join(a.cfg.Root, "runtimes", fmt.Sprintf("java%d", need))
	find := func() string {
		for _, g := range []string{"bin", "*/bin", "*/*/bin"} {
			if f, _ := filepath.Glob(filepath.Join(rt, filepath.FromSlash(g), exe)); len(f) > 0 && fits(f[0]) {
				return f[0]
			}
		}
		return ""
	}
	if p := find(); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("java"); err == nil && fits(p) {
		return p, nil
	}
	if osn != "windows" {
		return "", fmt.Errorf("This server needs Java %d.", need)
	}
	log(fmt.Sprintf("[MC Server Link] Downloading Java %d (one time only)...", need))
	var rel []struct {
		Binary struct {
			Package struct{ Link, Checksum string }
		}
	}
	if err := getJSON(fmt.Sprintf("https://api.adoptium.net/v3/assets/latest/%d/hotspot?architecture=x64&image_type=jre&os=windows&vendor=eclipse", need), &rel); err != nil {
		return "", err
	}
	if len(rel) == 0 || !strings.HasPrefix(rel[0].Binary.Package.Link, "https://") {
		return "", fmt.Errorf("Couldn't find Java %d to download.", need)
	}
	z := filepath.Join(a.cfg.Root, ".java.zip")
	defer os.Remove(z)
	if err := download(rel[0].Binary.Package.Link, z, sha256.New(), rel[0].Binary.Package.Checksum); err != nil {
		return "", err
	}
	if err := unzip(z, rt); err != nil {
		return "", errors.New("Couldn't unpack Java.")
	}
	if p := find(); p != "" {
		return p, nil
	}
	return "", errors.New("Java didn't install correctly.")
}
