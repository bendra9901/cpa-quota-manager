package process

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Identity pins down one process instance. PIDs are reused, so the creation
// time and image path must match as well before a process counts as ours.
type Identity struct {
	PID     uint32 `json:"pid"`
	Created int64  `json:"created"`
	Path    string `json:"path"`
}

func identify(pid uint32) (Identity, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return Identity{}, err
	}
	defer windows.CloseHandle(h)
	return identifyHandle(h, pid)
}

func identifyHandle(h windows.Handle, pid uint32) (Identity, error) {
	if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
		return Identity{}, errors.New("process has exited")
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return Identity{}, err
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return Identity{}, err
	}
	return Identity{PID: pid, Created: created.Nanoseconds(), Path: windows.UTF16ToString(buf[:n])}, nil
}

// Alive reports whether exactly this process instance is still running.
func (id Identity) Alive() bool {
	if id.PID == 0 {
		return false
	}
	cur, err := identify(id.PID)
	return err == nil && cur.Created == id.Created && strings.EqualFold(cur.Path, id.Path)
}

// openVerified opens a handle and re-checks the identity through that handle,
// so a later terminate cannot hit a recycled PID.
func (id Identity) openVerified(access uint32) (windows.Handle, error) {
	h, err := windows.OpenProcess(access|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id.PID)
	if err != nil {
		return 0, err
	}
	cur, err := identifyHandle(h, id.PID)
	if err != nil || cur.Created != id.Created || !strings.EqualFold(cur.Path, id.Path) {
		windows.CloseHandle(h)
		return 0, errors.New("process is no longer the one that was started")
	}
	return h, nil
}

func waitHandle(h windows.Handle, d time.Duration) bool {
	ev, _ := windows.WaitForSingleObject(h, uint32(d/time.Millisecond))
	return ev == windows.WAIT_OBJECT_0
}

// findByPath looks for a running process with the given image path.
func findByPath(path string) (Identity, bool) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return Identity{}, false
	}
	defer windows.CloseHandle(snap)
	base := filepath.Base(path)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if !strings.EqualFold(windows.UTF16ToString(pe.ExeFile[:]), base) {
			continue
		}
		if id, err := identify(pe.ProcessID); err == nil && strings.EqualFold(id.Path, path) {
			return id, true
		}
	}
	return Identity{}, false
}

// hidden starts a console program without a window, in its own process group so
// that a Ctrl+C in our terminal does not reach it.
func hidden(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
}

// BreakHelper is the hidden subcommand that delivers Ctrl+Break. It must run in
// a separate process because it swaps the console it is attached to.
const BreakHelper = "internal-send-break"

// SendBreak implements the BreakHelper subcommand.
func SendBreak(pidText string) error {
	pid, err := strconv.ParseUint(pidText, 10, 32)
	if err != nil || pid == 0 {
		return errors.New("invalid process id")
	}
	k32 := windows.NewLazySystemDLL("kernel32.dll")
	_, _, _ = k32.NewProc("FreeConsole").Call()
	if ok, _, err := k32.NewProc("AttachConsole").Call(uintptr(pid)); ok == 0 {
		return err
	}
	// The child leads its own group, so only that group receives the event.
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
}

func requestBreak(pid uint32) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, BreakHelper, strconv.FormatUint(uint64(pid), 10))
	hidden(cmd)
	return cmd.Run()
}
