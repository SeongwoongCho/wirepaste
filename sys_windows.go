package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	defaultKey = "ctrl+v"
	exeName    = "wirepaste.exe"
	runKey     = `Software\Microsoft\Windows\CurrentVersion\Run`
)

func appDir() string {
	d, _ := os.UserCacheDir() // %LocalAppData%
	return filepath.Join(d, "wirepaste")
}

func installedExe() string { return filepath.Join(appDir(), exeName) }
func webviewDir() string   { return filepath.Join(appDir(), "window") }

func place(self, exe string) error {
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	return writeFile(exe, data, 0o755)
}

func noWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008 | 0x00000200} // DETACHED_PROCESS, new group
}

func sshTool(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{
		filepath.Join(os.Getenv("SystemRoot"), "System32", "OpenSSH"),
		filepath.Join(os.Getenv("ProgramFiles"), "OpenSSH"),
		filepath.Join(os.Getenv("ProgramFiles"), "Git", "usr", "bin"),
	} {
		if p := filepath.Join(dir, name+".exe"); exists(p) {
			return p
		}
	}
	return name
}

// openURL is for computers without WebView2, see desktop_windows.go.
func openURL(url string) error {
	// Edge ships with Windows and can show the page as a plain window.
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		if edge := filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`); base != "" && exists(edge) {
			if exec.Command(edge, "--app="+url, "--window-size=780,860").Start() == nil {
				return nil
			}
		}
	}
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

// shellExecuteInfo is SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	size, mask                   uint32
	window                       uintptr
	verb, file, parameters, dir  *uint16
	show                         int32
	instance, idList, class, key uintptr
	hotKey                       uint32
	icon, process                uintptr
}

// openOutside opens a web page or a file with the program the user has chosen for it.
func openOutside(target string) error {
	const (
		singleThreaded = 2
		noAsync, noUI  = 0x100, 0x400
		normal         = 1
	)
	verb, _ := syscall.UTF16PtrFromString("open")
	file, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	// ShellExecute may put the value of a variable where the address says %NAME%, and the server must not learn it.
	expanded := make([]uint16, 32<<10)
	n, _, _ := expandVariables.Call(uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(&expanded[0])), uintptr(len(expanded)))
	if n == 0 || int(n) > len(expanded) || syscall.UTF16ToString(expanded) != target {
		return errors.New("it contains the name of a variable of this computer")
	}
	info := &shellExecuteInfo{mask: noAsync | noUI, verb: verb, file: file, show: normal}
	info.size = uint32(unsafe.Sizeof(*info))
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInitialize.Call(0, singleThreaded)
	defer coUninitialize.Call()
	if ok, _, err := shellExecute.Call(uintptr(unsafe.Pointer(info))); ok == 0 {
		return fmt.Errorf("Windows did not open it: %w", err)
	}
	return nil
}

// downloads asks for the folder, because people move it to another drive.
func downloads() string {
	id := &syscall.GUID{Data1: 0x374DE290, Data2: 0x123F, Data3: 0x4565, Data4: [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}}
	var path *[32 << 10]uint16
	knownFolder.Call(uintptr(unsafe.Pointer(id)), 0, 0, uintptr(unsafe.Pointer(&path)))
	if path == nil {
		return filepath.Join(homeDir(), "Downloads")
	}
	defer freeMemory.Call(uintptr(unsafe.Pointer(path)))
	n := 0
	for path[n] != 0 {
		n++
	}
	return syscall.UTF16ToString(path[:n])
}

func showInFolder(file string) error {
	cmd := exec.Command("explorer")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer /select,"` + file + `"`} // no file name holds a quote
	return cmd.Start()
}

// markDownloaded makes Windows ask before it runs something from this file, as for a file from a browser.
func markDownloaded(file string) {
	os.WriteFile(file+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o600)
}

// Windows does not show the arguments of a program to other ordinary users.
func sameUser(client, server string) bool { return true }

// lock makes sure that only one copy of the app runs. The system releases it when the process ends.
func lock(file string) bool {
	const noSharing = 0
	name, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return false
	}
	_, err = syscall.CreateFile(name, syscall.GENERIC_WRITE, noSharing, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	return err == nil
}

func setAutostart(exe string) error {
	const sz = 1
	value, err := syscall.UTF16FromString(`"` + exe + `" --login`)
	if err != nil {
		return err
	}
	key, _ := syscall.UTF16PtrFromString(runKey)
	name, _ := syscall.UTF16PtrFromString("wirepaste")
	if code, _, _ := setKeyValue.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(name)), sz,
		uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)*2)); code != 0 {
		return fmt.Errorf("start at login: %w", syscall.Errno(code))
	}
	return nil
}

func removeAutostart() {
	key, _ := syscall.UTF16PtrFromString(runKey)
	name, _ := syscall.UTF16PtrFromString("wirepaste")
	deleteKeyValue.Call(uintptr(syscall.HKEY_CURRENT_USER), uintptr(unsafe.Pointer(key)), uintptr(unsafe.Pointer(name)))
}

func startMenuLink() string {
	return filepath.Join(os.Getenv("APPDATA"), `Microsoft\Windows\Start Menu\Programs\wirepaste.lnk`)
}

// com is any COM object: a pointer to a table of functions.
type com struct{ methods *[32]uintptr }

// The next line keeps what the arguments point to alive and in its place during the call.
//
//go:uintptrescapes
func (c *com) call(method int, args ...uintptr) error {
	code, _, _ := syscall.SyscallN(c.methods[method], append([]uintptr{uintptr(unsafe.Pointer(c))}, args...)...)
	if int32(code) < 0 {
		return syscall.Errno(uint32(code))
	}
	return nil
}

// addShortcut puts the app into the Start menu. It is only a convenience, so errors do not matter.
func addShortcut(exe string) {
	const (
		queryInterface, release = 0, 2
		setDescription, setPath = 7, 20 // IShellLinkW
		save                    = 6     // IPersistFile
		inProcess               = 1
	)
	id := func(first uint32) *syscall.GUID {
		return &syscall.GUID{Data1: first, Data4: [8]byte{0xC0, 0, 0, 0, 0, 0, 0, 0x46}}
	}
	target, _ := syscall.UTF16PtrFromString(exe)
	about, _ := syscall.UTF16PtrFromString("Paste images into Claude Code and Codex over SSH")
	file, _ := syscall.UTF16PtrFromString(startMenuLink())
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	coInitialize.Call(0, 0)
	defer coUninitialize.Call()
	var link, disk *com
	coCreateInstance.Call(uintptr(unsafe.Pointer(id(0x00021401))), 0, inProcess, uintptr(unsafe.Pointer(id(0x000214F9))), uintptr(unsafe.Pointer(&link)))
	if link == nil {
		return
	}
	defer link.call(release)
	link.call(setPath, uintptr(unsafe.Pointer(target)))
	link.call(setDescription, uintptr(unsafe.Pointer(about)))
	link.call(queryInterface, uintptr(unsafe.Pointer(id(0x0000010B))), uintptr(unsafe.Pointer(&disk)))
	if disk == nil {
		return
	}
	defer disk.call(release)
	disk.call(save, uintptr(unsafe.Pointer(file)), 1)
}

func alert(text string) {
	msg, _ := syscall.UTF16PtrFromString(text)
	title, _ := syscall.UTF16PtrFromString("wirepaste")
	user32.NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(msg)), uintptr(unsafe.Pointer(title)), 0x10)
}

func removeApp() { os.Remove(startMenuLink()) }

// deleteApp removes the rest. A running program cannot delete its own file, and WebView2 needs a moment to end. A hidden
// cmd does it, and looks a second time.
func deleteApp() {
	cmd := exec.Command("cmd")
	noWindow(cmd)
	once := `ping -n 4 127.0.0.1 >nul & del /q "` + installedExe() + `" "` + filepath.Join(appDir(), "lock") + `" & rmdir /s /q "` + webviewDir() + `" "` + openedDir() + `" & rmdir "` + appDir() + `"`
	cmd.SysProcAttr.CmdLine = `cmd /c ` + once + ` & if exist "` + appDir() + `" (` + once + `)`
	cmd.Dir = os.TempDir()
	cmd.Start()
}

func clipboardProblem() string { return "" }

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")
	advapi32 = syscall.NewLazyDLL("advapi32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")

	setKeyValue    = advapi32.NewProc("RegSetKeyValueW")
	deleteKeyValue = advapi32.NewProc("RegDeleteKeyValueW")

	coInitialize     = ole32.NewProc("CoInitializeEx")
	coUninitialize   = ole32.NewProc("CoUninitialize")
	coCreateInstance = ole32.NewProc("CoCreateInstance")

	openClipboard    = user32.NewProc("OpenClipboard")
	closeClipboard   = user32.NewProc("CloseClipboard")
	formatAvailable  = user32.NewProc("IsClipboardFormatAvailable")
	getClipboardData = user32.NewProc("GetClipboardData")
	registerFormat   = user32.NewProc("RegisterClipboardFormatW")
	globalLock       = kernel32.NewProc("GlobalLock")
	globalUnlock     = kernel32.NewProc("GlobalUnlock")
	globalSize       = kernel32.NewProc("GlobalSize")
	expandVariables  = kernel32.NewProc("ExpandEnvironmentStringsW")
	moveMemory       = kernel32.NewProc("RtlMoveMemory")
	knownFolder      = shell32.NewProc("SHGetKnownFolderPath")
	freeMemory       = ole32.NewProc("CoTaskMemFree")
	shellExecute     = shell32.NewProc("ShellExecuteExW")
	dragQueryFile    = shell32.NewProc("DragQueryFileW")
)

const (
	cfDIB   = 8
	cfHDROP = 15
)

func pngFormat() uintptr {
	name, _ := syscall.UTF16PtrFromString("PNG")
	f, _, _ := registerFormat.Call(uintptr(unsafe.Pointer(name)))
	return f
}

func available(format uintptr) bool {
	ok, _, _ := formatAvailable.Call(format)
	return ok != 0
}

func withClipboard(f func() ([]byte, error)) ([]byte, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := 0; ; i++ {
		if ok, _, _ := openClipboard.Call(0); ok != 0 {
			break
		}
		if i == 20 {
			return nil, errors.New("another program is holding the clipboard")
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer closeClipboard.Call()
	return f()
}

func clipboardBytes(format uintptr) []byte {
	h, _, _ := getClipboardData.Call(format)
	if h == 0 {
		return nil
	}
	size, _, _ := globalSize.Call(h)
	p, _, _ := globalLock.Call(h)
	if p == 0 || size == 0 {
		return nil
	}
	defer globalUnlock.Call(h)
	buf := make([]byte, size)
	moveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), p, size)
	return buf
}

// copiedImageFile returns the one image file copied in Explorer, if that is what was copied.
func copiedImageFile() string {
	if !available(cfHDROP) {
		return ""
	}
	h, _, _ := getClipboardData.Call(cfHDROP)
	if h == 0 {
		return ""
	}
	if n, _, _ := dragQueryFile.Call(h, 0xFFFFFFFF, 0, 0); n != 1 {
		return ""
	}
	buf := make([]uint16, 32768)
	dragQueryFile.Call(h, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if p := syscall.UTF16ToString(buf); fileType(p) != "" {
		return p
	}
	return ""
}

// clipboardType names the type of the image in the clipboard, or "".
func clipboardType() (string, error) {
	if available(pngFormat()) || available(cfDIB) && !available(cfHDROP) {
		return "image/png", nil
	}
	if !available(cfHDROP) {
		return "", nil
	}
	p, err := withClipboard(func() ([]byte, error) { return []byte(copiedImageFile()), nil })
	if len(p) == 0 && available(cfDIB) {
		return "image/png", err
	}
	return fileType(string(p)), err
}

func clipboardImage() ([]byte, error) {
	var dib []byte
	var file string
	png, err := withClipboard(func() ([]byte, error) {
		if data := clipboardBytes(pngFormat()); isPNG(data) {
			return data, nil
		}
		if file = copiedImageFile(); file == "" {
			dib = clipboardBytes(cfDIB)
		}
		return nil, nil
	})
	switch {
	case err != nil || png != nil:
		return png, err
	case file != "":
		return readImageFile(file)
	case dib != nil:
		img, err := decodeDIB(dib)
		if err != nil {
			return nil, err
		}
		return encodePNG(img)
	}
	return nil, nil
}

func isPNG(b []byte) bool {
	return len(b) > len(pngMagic) && string(b[:len(pngMagic)]) == string(pngMagic)
}
