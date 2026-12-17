//go:build windows

// Command setup is ScrewLogger-Setup.exe: a one-click installer for the agent.
// It carries the release's monsvc.exe inside it, plus the server URL and the
// install key (stamped at build time by scripts\build-setup.ps1). Double-click
// on a PC → UAC → it whitelists the agent in Defender, installs or upgrades the
// monsvc service, and on a fresh install registers the PC with the server (no
// per-PC token step). An existing install keeps its agent.yaml and token.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"screwlogger/internal/agent"
)

//go:embed payload
var payload embed.FS

// Stamped by scripts\build-setup.ps1 via -ldflags -X.
var (
	serverURL = ""
	enrollKey = ""
	version   = "dev"
)

const (
	serviceName = "monsvc"
	defaultDir  = `C:\ScrewLogger`
	defaultData = `C:\ProgramData\monsvc`
)

func main() {
	server := flag.String("server", serverURL, "server URL")
	key := flag.String("key", enrollKey, "install key")
	quiet := flag.Bool("quiet", false, "do not wait for Enter before closing")
	flag.Parse()

	if !windows.GetCurrentProcessToken().IsElevated() {
		if err := relaunchElevated(); err != nil {
			fmt.Println("ScrewLogger setup needs administrator rights:", err)
			pause(*quiet)
			os.Exit(1)
		}
		return // the elevated copy does the work in its own window
	}

	fmt.Printf("ScrewLogger setup %s\n\n", version)
	if err := run(*server, *key); err != nil {
		fmt.Printf("\nSETUP FAILED: %v\n", err)
		pause(*quiet)
		os.Exit(1)
	}
	pause(*quiet)
}

func run(server, key string) error {
	bin, err := payload.ReadFile("payload/monsvc.exe")
	if err != nil {
		return fmt.Errorf("this setup.exe has no agent inside it (build it with scripts\build-setup.ps1)")
	}

	installed, exists, err := agent.InstalledServiceExe(serviceName)
	if err != nil {
		return fmt.Errorf("checking for an existing install: %w", err)
	}
	dataDir := defaultData
	if exists {
		if cfg, err := agent.LoadConfig(filepath.Join(filepath.Dir(installed), "agent.yaml")); err == nil && cfg.DataDir != "" {
			dataDir = cfg.DataDir
		}
	} else {
		installed = filepath.Join(defaultDir, "monsvc.exe")
	}
	dir := filepath.Dir(installed)

	// 1. Whitelist before the binary lands (an AV may have its own rules, so a
	// failure here is reported, not fatal).
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := agent.AddDefenderExclusions([]string{dir, dataDir}, "monsvc.exe"); err != nil {
		fmt.Printf("1. Defender exclusions: could not add (%v) - continuing\n", err)
	} else {
		fmt.Printf("1. Defender exclusions added: %s, %s\n", dir, dataDir)
	}

	if exists {
		return upgrade(installed, bin)
	}
	return freshInstall(installed, bin, dataDir, server, key)
}

// upgrade replaces the binary of an installed service in place; agent.yaml and
// the device token are untouched.
func upgrade(installed string, bin []byte) error {
	fmt.Printf("2. ScrewLogger is already installed at %s - upgrading in place\n", installed)
	t0 := time.Now()
	if err := agent.StopService(serviceName); err != nil {
		return fmt.Errorf("stopping the service: %w", err)
	}
	if err := agent.WaitServiceStopped(serviceName, 30*time.Second); err != nil {
		return err
	}
	fmt.Printf("   service stopped (%s)\n", time.Since(t0).Round(time.Second))
	agent.KillProcessesByPath(installed)
	var writeErr error
	for i := 0; i < 20; i++ { // a just-killed process can hold the file briefly
		if writeErr = os.WriteFile(installed, bin, 0o755); writeErr == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	// Always restart: on the old binary if the write failed.
	startErr := agent.StartService(serviceName)
	if writeErr != nil {
		return fmt.Errorf("replacing %s: %w (service restarted on the old version)", installed, writeErr)
	}
	if startErr != nil {
		return fmt.Errorf("starting the service: %w", startErr)
	}
	fmt.Println("3. Service restarted on the new version.")
	fmt.Println("\nDone: ScrewLogger is upgraded and running.")
	return nil
}

func freshInstall(installed string, bin []byte, dataDir, server, key string) error {
	if server == "" || key == "" {
		return fmt.Errorf("this setup.exe has no server address or install key built in")
	}
	if err := os.WriteFile(installed, bin, 0o755); err != nil {
		return fmt.Errorf("writing %s: %w", installed, err)
	}
	fmt.Printf("2. Agent copied to %s\n", installed)

	machineID, err := agent.MachineID()
	if err != nil {
		return fmt.Errorf("reading this PC's MachineGuid: %w", err)
	}
	host, _ := os.Hostname()
	res, err := agent.EnrollDevice(context.Background(), server, key, machineID, host)
	if err != nil {
		return fmt.Errorf("registering this PC with the server %s: %w", server, err)
	}
	if res.Reused {
		fmt.Printf("3. Re-registered with the server as %q (this PC was installed before; its history is kept)\n", res.Name)
	} else {
		fmt.Printf("3. Registered with the server as %q\n", res.Name)
	}

	if err := agent.WriteConfig(filepath.Dir(installed), server, res.Token, dataDir, false); err != nil {
		return fmt.Errorf("writing agent.yaml: %w", err)
	}
	if err := agent.InstallService(installed, serviceName, "ScrewLogger Monitor", "ScrewLogger usage monitor (SYSTEM)"); err != nil {
		return fmt.Errorf("installing the service: %w", err)
	}
	if err := agent.StartService(serviceName); err != nil {
		return fmt.Errorf("starting the service: %w", err)
	}
	fmt.Println("4. Service installed and started.")
	fmt.Printf("\nDone: this PC shows up on the dashboard as %q within a minute of someone being signed in.\n", res.Name)
	return nil
}

// relaunchElevated re-runs this exe with the same arguments through UAC. Run
// from a network share it first copies itself to %TEMP%: the elevated logon
// often cannot read the share (its saved credentials and drive mappings belong
// to the non-elevated logon).
func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if onNetwork(exe) {
		local := filepath.Join(os.TempDir(), "ScrewLogger-Setup.exe")
		b, err := os.ReadFile(exe)
		if err != nil {
			return err
		}
		if err := os.WriteFile(local, b, 0o755); err != nil {
			return err
		}
		exe = local
	}
	args := make([]string, len(os.Args)-1)
	for i, a := range os.Args[1:] {
		args[i] = syscall.EscapeArg(a)
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(strings.Join(args, " "))
	cwd, _ := windows.UTF16PtrFromString(filepath.Dir(exe))
	return windows.ShellExecute(0, verb, file, params, cwd, windows.SW_NORMAL)
}

// onNetwork reports whether path is a UNC path or on a mapped network drive.
func onNetwork(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(path) + `\`)
	return err == nil && windows.GetDriveType(root) == windows.DRIVE_REMOTE
}

func pause(quiet bool) {
	if quiet {
		return
	}
	fmt.Print("\nPress Enter to close this window.")
	fmt.Scanln()
}
