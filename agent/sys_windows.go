package main

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	_ "embed"

	"fyne.io/systray"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

//go:embed icon.ico
var icon []byte

var k32 = windows.NewLazySystemDLL("kernel32.dll")

func hideWindow(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
func openURL(u string) {
	windows.ShellExecute(0, windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(u), nil, nil, windows.SW_SHOWNORMAL)
}
func memory() (total, free int) {
	var m struct {
		Len, Load                      uint32
		Total, Avail, a, b, c, d, extd uint64
	}
	m.Len = uint32(unsafe.Sizeof(m))
	if r, _, _ := k32.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0, 0
	}
	return int(m.Total >> 20), int(m.Avail >> 20)
}
func diskFree(p string) uint64 {
	var f uint64
	windows.GetDiskFreeSpaceEx(windows.StringToUTF16Ptr(p), &f, nil, nil)
	return f
}

// While a server is on, the PC must not go to sleep: sleeping freezes the server and Paper then shuts it down.
var awake = make(chan bool, 8)
var lastAwake bool

func init() {
	go func() {
		runtime.LockOSThread() // the setting belongs to the thread that made it
		p := k32.NewProc("SetThreadExecutionState")
		for on := range awake {
			f := uintptr(0x80000000)
			if on {
				f |= 1
			}
			p.Call(f)
		}
	}()
}
func keepAwake(on bool) {
	if on != lastAwake {
		lastAwake = on
		awake <- on
	}
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func autostart() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue("MCServerLink")
	return err == nil
}
func setAutostart(on bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	if on {
		exe, _ := os.Executable()
		k.SetStringValue("MCServerLink", `"`+exe+`"`)
	} else {
		k.DeleteValue("MCServerLink")
	}
}

func runUI(a *Agent) {
	systray.Run(func() {
		systray.SetIcon(icon)
		systray.SetTooltip("MC Server Link")
		st := systray.AddMenuItem("Starting...", "")
		st.Disable()
		a.status = func(s string) { st.SetTitle(s); systray.SetTooltip("MC Server Link: " + s) }
		systray.AddSeparator()
		open := systray.AddMenuItem("Open website", "")
		fold := systray.AddMenuItem("Open servers folder", "")
		auto := systray.AddMenuItemCheckbox("Start with Windows", "", autostart())
		systray.AddSeparator()
		q := systray.AddMenuItem("Stop servers and quit", "")
		systray.SetOnTapped(func() { openURL(site) })
		go a.run()
		go func() {
			for {
				select {
				case <-open.ClickedCh:
					openURL(site)
				case <-fold.ClickedCh:
					openURL(a.serversDir())
				case <-auto.ClickedCh:
					if auto.Checked() {
						auto.Uncheck()
						setAutostart(false)
					} else {
						auto.Check()
						setAutostart(true)
					}
				case <-q.ClickedCh:
					q.Disable()
					a.status("Stopping servers...")
					a.shutdown()
					systray.Quit()
					return
				}
			}
		}()
	}, func() {})
}
