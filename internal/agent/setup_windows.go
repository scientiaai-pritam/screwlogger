//go:build windows

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"

	"screwlogger/internal/protocol"
)

// MachineID returns the Windows MachineGuid, the stable per-installation ID the
// server uses to recognize a reinstall on the same PC.
func MachineID() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`,
		registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", err
	}
	defer k.Close()
	v, _, err := k.GetStringValue("MachineGuid")
	return v, err
}

// EnrollDevice registers this PC with the server's POST /v1/enroll using the
// install key, returning the device token. The key and token are never logged.
func EnrollDevice(ctx context.Context, serverURL, enrollKey, machineID, hostname string) (protocol.EnrollResponse, error) {
	var out protocol.EnrollResponse
	body, _ := json.Marshal(protocol.EnrollRequest{EnrollKey: enrollKey, MachineID: machineID, Hostname: hostname})
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(serverURL, "/")+"/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return out, fmt.Errorf("server answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return out, err
	}
	if out.Token == "" {
		return out, errors.New("server returned no token")
	}
	return out, nil
}

// InstalledServiceExe returns the binary path of the named service, or ok=false
// when the service is not installed.
func InstalledServiceExe(name string) (path string, ok bool, err error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", false, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil {
		return "", false, err
	}
	return cleanBinaryPath(cfg.BinaryPathName), true, nil
}

// WaitServiceStopped waits until the named service reports Stopped.
func WaitServiceStopped(name string, timeout time.Duration) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()
	return waitStopped(s, timeout)
}

// KillProcessesByPath terminates every process whose image is exePath. Watchers
// that escaped the service's kill-on-close job outlive a service stop and keep
// the binary locked, so an in-place upgrade clears them first.
func KillProcessesByPath(exePath string) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, pe.ProcessID)
		if err != nil {
			continue
		}
		var buf [syscall.MAX_PATH]uint16
		size := uint32(len(buf))
		if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) == nil &&
			strings.EqualFold(windows.UTF16ToString(buf[:size]), exePath) {
			windows.TerminateProcess(h, 1)
		}
		windows.CloseHandle(h)
	}
}

// AddDefenderExclusions whitelists the install and data folders and the agent
// process in Microsoft Defender, before the binary lands, so Defender never
// quarantines the agent or a later auto-update download.
func AddDefenderExclusions(dirs []string, process string) error {
	quoted := make([]string, len(dirs))
	for i, d := range dirs {
		quoted[i] = "'" + strings.ReplaceAll(d, "'", "''") + "'"
	}
	script := fmt.Sprintf("Add-MpPreference -ExclusionPath %s -ExclusionProcess '%s'", strings.Join(quoted, ","), process)
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		// PowerShell's error record is a multi-line dump; its first line says it.
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%s", strings.TrimSpace(first))
	}
	return nil
}
