//go:build windows

package winutil

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002

	autoStartKeyPath   = `Software\Microsoft\Windows\CurrentVersion\Run`
	autoStartValueName = "WorkHub"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procOpenClip     = user32.NewProc("OpenClipboard")
	procCloseClip    = user32.NewProc("CloseClipboard")
	procEmptyClip    = user32.NewProc("EmptyClipboard")
	procSetClipData  = user32.NewProc("SetClipboardData")
	procGlobalAlloc  = kernel32.NewProc("GlobalAlloc")
	procGlobalLock   = kernel32.NewProc("GlobalLock")
	procGlobalUnlock = kernel32.NewProc("GlobalUnlock")
	procGlobalFree   = kernel32.NewProc("GlobalFree")
	procRtlMoveMem   = kernel32.NewProc("RtlMoveMemory")
)

// CopyToClipboard copies UTF-8 text to the Windows clipboard via pure Win32
// calls with zero subprocesses or console flashes.
func CopyToClipboard(text string) error {
	utf16, err := windows.UTF16FromString(text)
	if err != nil {
		return fmt.Errorf("encode utf16: %w", err)
	}
	byteLen := uintptr(len(utf16) * 2)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	r, _, err := procOpenClip.Call(0)
	if r == 0 {
		return fmt.Errorf("OpenClipboard failed: %w", err)
	}
	defer procCloseClip.Call()

	r, _, err = procEmptyClip.Call()
	if r == 0 {
		return fmt.Errorf("EmptyClipboard failed: %w", err)
	}

	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed: %w", err)
	}

	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock failed: %w", err)
	}

	procRtlMoveMem.Call(ptr, uintptr(unsafe.Pointer(&utf16[0])), byteLen)
	procGlobalUnlock.Call(hMem)

	r, _, err = procSetClipData.Call(cfUnicodeText, hMem)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData failed: %w", err)
	}
	// Ownership of hMem transfers to the system on success.
	return nil
}

// GetLocalLANIP returns the preferred local IPv4 address for LAN connections.
func GetLocalLANIP() string {
	// Preferred: ask OS routing table for the default outbound interface IP.
	if conn, err := net.Dial("udp4", "8.8.8.8:80"); err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			if ip4 := addr.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
				return ip4.String()
			}
		}
	}

	// Fallback: inspect active non-loopback network interfaces.
	ifaces, err := net.Interfaces()
	if err == nil {
		var fallback string
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				ip4 := ip.To4()
				if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
					continue
				}
				if ip4.IsPrivate() {
					return ip4.String()
				}
				if fallback == "" {
					fallback = ip4.String()
				}
			}
		}
		if fallback != "" {
			return fallback
		}
	}

	return "127.0.0.1"
}

// BuildConnectURL returns the external Streamable HTTP URL for clients.
// Wildcard listen hosts (empty, 0.0.0.0, ::) are substituted with GetLocalLANIP().
func BuildConnectURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "http://" + GetLocalLANIP() + ":9090/mcp"
	}
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = GetLocalLANIP()
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("http://%s:%s/mcp", host, port)
}

// IsAutoStartEnabled reports whether HKCU\...\Run\WorkHub exists.
func IsAutoStartEnabled() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, autoStartKeyPath, registry.QUERY_VALUE)
	if err != nil {
		if err == registry.ErrNotExist {
			return false, nil
		}
		return false, err
	}
	defer k.Close()

	_, _, err = k.GetStringValue(autoStartValueName)
	if err != nil {
		if err == registry.ErrNotExist {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SetAutoStart adds or removes the HKCU\...\Run\WorkHub entry (no admin needed).
func SetAutoStart(enable bool) error {
	if !enable {
		k, err := registry.OpenKey(registry.CURRENT_USER, autoStartKeyPath, registry.SET_VALUE)
		if err != nil {
			if err == registry.ErrNotExist {
				return nil
			}
			return err
		}
		defer k.Close()
		err = k.DeleteValue(autoStartValueName)
		if err == registry.ErrNotExist {
			return nil
		}
		return err
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, autoStartKeyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(autoStartValueName, fmt.Sprintf(`"%s"`, exePath))
}

// OpenInNotepad launches Notepad visibly on the given file path without tying it
// to any Job Object so it outlives WorkHub if desired.
func OpenInNotepad(filePath string) error {
	cmd := exec.Command("notepad.exe", filePath)
	return cmd.Start()
}
