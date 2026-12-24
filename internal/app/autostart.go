package app

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Autostart registers a per-user logon task. When policy forbids that without
// administrator rights it falls back to the per-user Run key.
type Autostart struct {
	// Name is the scheduled task and registry value name.
	Name string
}

// DefaultAutostart is the entry managed by the CLI and the dashboard.
var DefaultAutostart = Autostart{Name: "CPA Quota Manager"}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func schtasks(args ...string) error {
	cmd := exec.Command(windowsTool("schtasks.exe"), args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("schtasks: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func windowsTool(name string) string {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return name
	}
	return dir + `\` + name
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func taskXML(sid, exe, args string) string {
	return `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Starts CPA Quota Manager in the background at logon.</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>` + esc(sid) + `</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Author"><UserId>` + esc(sid) + `</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Enabled>true</Enabled>
  </Settings>
  <Actions Context="Author"><Exec><Command>` + esc(exe) + `</Command><Arguments>` + esc(args) + `</Arguments></Exec></Actions>
</Task>`
}

// Enable installs the entry and reports which mechanism was used.
func (s Autostart) Enable(configPath string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	args := `start --background --config "` + configPath + `"`
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "cpaqm-task-*.xml")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	err = binary.Write(f, binary.LittleEndian, append([]uint16{0xFEFF}, utf16.Encode([]rune(taskXML(u.Uid, exe, args)))...))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	taskErr := schtasks("/create", "/tn", s.Name, "/xml", f.Name(), "/f")
	if taskErr == nil {
		_ = s.removeRunKey()
		return "Task Scheduler", nil
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return "", errors.Join(taskErr, err)
	}
	defer k.Close()
	if err := k.SetStringValue(s.Name, `"`+exe+`" `+args); err != nil {
		return "", errors.Join(taskErr, err)
	}
	return "Run registry key (Task Scheduler was not permitted)", nil
}

func (s Autostart) removeRunKey() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(s.Name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// Disable removes every entry this program may have created.
func (s Autostart) Disable() error {
	var taskErr error
	if s.taskExists() {
		taskErr = schtasks("/delete", "/tn", s.Name, "/f")
	}
	return errors.Join(taskErr, s.removeRunKey())
}

func (s Autostart) taskExists() bool { return schtasks("/query", "/tn", s.Name) == nil }

// Status returns the active mechanism, or "" when autostart is off.
func (s Autostart) Status() string {
	if s.taskExists() {
		return "Task Scheduler"
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	if _, _, err := k.GetStringValue(s.Name); err == nil {
		return "Run registry key"
	}
	return ""
}
