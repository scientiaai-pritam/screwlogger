//go:build windows

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"screwlogger/internal/protocol"
)

const (
	promptRetry   = 5 * time.Second // relaunch delay after the popup died unanswered
	registerRetry = time.Minute     // retry delay for reporting a designer to the server
	promptTick    = 5 * time.Second // reconcile cadence besides session events
)

// designerPrompter runs in the SYSTEM service. It keeps the sign-in popup up
// in the console session whenever nobody is identified for the current
// Windows sign-in (see IdentityTracker for when that is), records the answer,
// and reports it to the server's designer registry.
type designerPrompter struct {
	tracker *IdentityTracker
	client  *designerClient
	exe     string
	poke    chan struct{}
	results chan promptResult

	consoleSession func() uint32
	queryToken     func(uint32) (windows.Token, error)

	proc      windows.Handle // running popup, 0 when none
	procLogon string
	nextTry   time.Time
	nextReg   time.Time
}

type promptResult struct {
	proc  windows.Handle
	logon string
	d     protocol.Designer
	err   error
}

func newDesignerPrompter(cfg Config, exe string) *designerPrompter {
	return &designerPrompter{
		tracker: NewIdentityTracker(filepath.Join(cfg.DataDir, "designer.json"), cfg.DesignerRelock(), bootTime(), time.Now),
		client:  newDesignerClient(cfg, filepath.Join(cfg.DataDir, "designers.json")),
		exe:     exe,
		poke:    make(chan struct{}, 1),
		results: make(chan promptResult, 4),

		consoleSession: windows.WTSGetActiveConsoleSessionId,
		queryToken: func(sid uint32) (windows.Token, error) {
			var tok windows.Token
			err := windows.WTSQueryUserToken(sid, &tok)
			return tok, err
		},
	}
}

// SessionEvent handles a WTS session notification from the SCM.
func (p *designerPrompter) SessionEvent(eventType, sessionID uint32) {
	if sessionID == p.consoleSession() {
		switch eventType {
		case windows.WTS_SESSION_LOCK:
			p.tracker.Locked()
		case windows.WTS_SESSION_UNLOCK:
			if p.tracker.Unlocked() {
				log.Printf("designer: unlocked after a long lock - asking who is using the PC")
			}
		}
	}
	select {
	case p.poke <- struct{}{}:
	default:
	}
}

// Run keeps the popup reconciled until ctx is cancelled.
func (p *designerPrompter) Run(ctx context.Context) {
	tick := time.NewTicker(promptTick)
	defer tick.Stop()
	defer p.killPrompt()
	for {
		p.reconcile(ctx)
		p.registerPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-p.poke:
		case <-tick.C:
		case r := <-p.results:
			p.handleResult(r)
		}
	}
}

func (p *designerPrompter) reconcile(ctx context.Context) {
	sid := p.consoleSession()
	if sid == noConsoleSession || sid == 0 {
		p.tracker.Observe("") // signed out: the next sign-in starts unidentified
		p.killPrompt()
		return
	}
	tok, err := p.queryToken(sid)
	if err != nil {
		return // at the login screen, or transient: decide on the next pass
	}
	defer tok.Close()
	logon, err := logonID(sid, tok)
	if err != nil {
		return
	}
	if !p.tracker.Observe(logon) {
		p.killPrompt()
		return
	}
	if p.proc != 0 && p.procLogon == logon {
		return // already asking
	}
	p.killPrompt()
	if time.Now().Before(p.nextTry) {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	known := p.client.Known(cctx)
	cancel()
	host, _ := os.Hostname()
	input, _ := json.Marshal(PromptInput{Known: known, PC: host})
	proc, out, err := spawnPromptProcess(tok, p.exe, []string{"-identify"}, input)
	if err != nil {
		log.Printf("designer: launch popup: %v", err)
		p.nextTry = time.Now().Add(promptRetry)
		return
	}
	log.Printf("designer: asking who is using the PC (session %d)", sid)
	p.proc, p.procLogon = proc, logon
	go func() {
		defer out.Close()
		var d protocol.Designer
		b, err := io.ReadAll(io.LimitReader(out, 4096))
		if err == nil {
			err = json.Unmarshal(b, &d)
		}
		p.results <- promptResult{proc: proc, logon: logon, d: d, err: err}
	}()
}

func (p *designerPrompter) handleResult(r promptResult) {
	defer windows.CloseHandle(r.proc)
	if r.proc != p.proc {
		return // a popup this loop already replaced or killed
	}
	p.proc = 0
	code, err := protocol.NormalizeDesignerCode(r.d.Code)
	name, nerr := protocol.NormalizeDesignerName(r.d.Name)
	if r.err != nil || err != nil || nerr != nil {
		log.Printf("designer: popup closed without an answer - asking again")
		p.nextTry = time.Now().Add(promptRetry)
		return
	}
	p.tracker.Identify(r.logon, protocol.Designer{Code: code, Name: name})
	p.nextReg = time.Time{}
	log.Printf("designer: %s identified", code)
}

func (p *designerPrompter) registerPending(ctx context.Context) {
	d, ok := p.tracker.PendingRegistration()
	if !ok || time.Now().Before(p.nextReg) {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stored, err := p.client.Register(cctx, d)
	if err != nil {
		p.nextReg = time.Now().Add(registerRetry)
		return
	}
	p.tracker.MarkRegistered(stored)
}

func (p *designerPrompter) killPrompt() {
	if p.proc != 0 {
		windows.TerminateProcess(p.proc, 1) // its reader reports, handleResult closes
		p.proc = 0
	}
}

// tokenStatistics mirrors winnt.h TOKEN_STATISTICS.
type tokenStatistics struct {
	TokenID            windows.LUID
	AuthenticationID   windows.LUID
	ExpirationTime     int64
	TokenType          uint32
	ImpersonationLevel uint32
	DynamicCharged     uint32
	DynamicAvailable   uint32
	GroupCount         uint32
	PrivilegeCount     uint32
	ModifiedID         windows.LUID
}

// logonID identifies one Windows sign-in: the session plus the logon-session
// LUID, which is new for every sign-in (and restarts only with a reboot, which
// IdentityTracker handles via the boot time).
func logonID(sid uint32, tok windows.Token) (string, error) {
	var st tokenStatistics
	var n uint32
	if err := windows.GetTokenInformation(tok, windows.TokenStatistics, (*byte)(unsafe.Pointer(&st)), uint32(unsafe.Sizeof(st)), &n); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%x-%x", sid, st.AuthenticationID.HighPart, st.AuthenticationID.LowPart), nil
}

var procGetTickCount64 = kernel32.NewProc("GetTickCount64")

// bootTime is when the OS started (now minus uptime).
func bootTime() time.Time {
	ms, _, _ := procGetTickCount64.Call()
	return time.Now().Add(-time.Duration(ms) * time.Millisecond)
}

// spawnPromptProcess launches exe as the token's user on the session's
// interactive desktop, feeds input to its stdin, and returns its process handle
// and stdout. Like the watcher it is placed, best-effort, in the service's
// kill-on-close job, so a service restart never leaves an orphan popup.
func spawnPromptProcess(tok windows.Token, exe string, args []string, input []byte) (windows.Handle, *os.File, error) {
	env, err := createEnvironmentBlock(tok)
	if err != nil {
		return 0, nil, fmt.Errorf("environment block: %w", err)
	}
	defer destroyEnvironmentBlock(env)
	line := `"` + exe + `"`
	for _, a := range args {
		line += " " + syscall.EscapeArg(a)
	}
	cl, _ := windows.UTF16PtrFromString(line)
	exePtr, _ := windows.UTF16PtrFromString(exe)
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)

	// The child's pipe ends must be inheritable; ForkLock keeps any concurrent
	// os/exec launch in this process from inheriting them too.
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	syscall.ForkLock.Lock()
	var inR, inW, outR, outW windows.Handle
	if err := windows.CreatePipe(&inR, &inW, sa, 0); err != nil {
		syscall.ForkLock.Unlock()
		return 0, nil, err
	}
	if err := windows.CreatePipe(&outR, &outW, sa, 0); err != nil {
		windows.CloseHandle(inR)
		windows.CloseHandle(inW)
		syscall.ForkLock.Unlock()
		return 0, nil, err
	}
	windows.SetHandleInformation(inW, windows.HANDLE_FLAG_INHERIT, 0)
	windows.SetHandleInformation(outR, windows.HANDLE_FLAG_INHERIT, 0)
	si := &windows.StartupInfo{
		Cb: uint32(unsafe.Sizeof(windows.StartupInfo{})), Desktop: desktop,
		Flags: windows.STARTF_USESTDHANDLES, StdInput: inR, StdOutput: outW, StdErr: outW,
	}
	var pi windows.ProcessInformation
	err = windows.CreateProcessAsUser(tok, exePtr, cl, nil, nil, true,
		windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW|windows.CREATE_SUSPENDED,
		env, nil, si, &pi)
	windows.CloseHandle(inR)
	windows.CloseHandle(outW)
	syscall.ForkLock.Unlock()
	if err != nil {
		windows.CloseHandle(inW)
		windows.CloseHandle(outR)
		return 0, nil, err
	}
	if job, jerr := getWatcherJob(); jerr == nil {
		if aerr := assignWatcherToJob(job, pi.Process); aerr != nil {
			log.Printf("designer: popup not placed in kill-on-close job (running anyway): %v", aerr)
		}
	}
	windows.ResumeThread(pi.Thread)
	windows.CloseHandle(pi.Thread)
	stdin := os.NewFile(uintptr(inW), "popup-stdin")
	stdin.Write(input)
	stdin.Close()
	return pi.Process, os.NewFile(uintptr(outR), "popup-stdout"), nil
}
