//go:build windows

package agent

import (
	"log"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// An open handle on a removable drive makes Windows refuse "Safely Remove"
// ("device in use") unless its owner closes the handle when asked. The USB
// watcher holds such a handle, so it registers for the drive's removal
// notifications with CM_Register_Notification (Win8+, works in a service: no
// window needed) and closes the handle on query-remove.

var (
	cfgmgr32                     = windows.NewLazySystemDLL("cfgmgr32.dll")
	procCMRegisterNotification   = cfgmgr32.NewProc("CM_Register_Notification")
	procCMUnregisterNotification = cfgmgr32.NewProc("CM_Unregister_Notification")
)

const (
	cmNotifyFilterTypeDeviceHandle  = 1 // CM_NOTIFY_FILTER_TYPE_DEVICEHANDLE
	cmNotifyActionDeviceQueryRemove = 2 // CM_NOTIFY_ACTION_DEVICEQUERYREMOVE
	cmNotifyActionDeviceRemovePend  = 4 // CM_NOTIFY_ACTION_DEVICEREMOVEPENDING (surprise removal)
	cmNotifyActionDeviceRemoveDone  = 5 // CM_NOTIFY_ACTION_DEVICEREMOVECOMPLETE
)

// cmNotifyFilter mirrors CM_NOTIFY_FILTER (416 bytes on x64) for the
// device-handle filter type; the union's largest member is a 200-WCHAR id.
type cmNotifyFilter struct {
	Size       uint32
	Flags      uint32
	FilterType uint32
	Reserved   uint32
	Target     windows.Handle
	_          [400 - unsafe.Sizeof(windows.Handle(0))]byte
}

// Registered release funcs, keyed by the id passed to Windows as the callback
// context (a plain number, so no Go pointer crosses into Windows).
var (
	removalMu     sync.Mutex
	removalFns    = map[uintptr]func(){}
	removalNextID uintptr
	// Built once: syscall.NewCallback never frees a callback.
	removalCB = syscall.NewCallback(func(_, ctx, action, _, _ uintptr) uintptr {
		switch uint32(action) { // a 32-bit enum: the register's upper half is undefined
		case cmNotifyActionDeviceQueryRemove, cmNotifyActionDeviceRemovePend, cmNotifyActionDeviceRemoveDone:
			removalMu.Lock()
			release := removalFns[ctx]
			removalMu.Unlock()
			if release != nil {
				release()
			}
		}
		return 0 // ERROR_SUCCESS: never veto the removal
	})
)

// onDeviceRemoval calls release when the device behind h is about to be (or
// has been) removed. It returns the unregister func, which must not be called
// from inside release (Windows forbids unregistering from the callback). On
// failure it logs and returns a no-op: tracking still works, only eject may be
// refused while the drive is watched.
func onDeviceRemoval(h windows.Handle, release func()) (unregister func()) {
	if err := procCMRegisterNotification.Find(); err != nil {
		log.Printf("share(usb): removal notifications unavailable: %v", err)
		return func() {}
	}
	removalMu.Lock()
	removalNextID++
	id := removalNextID
	removalFns[id] = release
	removalMu.Unlock()

	f := cmNotifyFilter{FilterType: cmNotifyFilterTypeDeviceHandle, Target: h}
	f.Size = uint32(unsafe.Sizeof(f))
	var notify uintptr
	r, _, _ := procCMRegisterNotification.Call(uintptr(unsafe.Pointer(&f)), id, removalCB, uintptr(unsafe.Pointer(&notify)))
	if r != 0 { // CR_SUCCESS
		removalMu.Lock()
		delete(removalFns, id)
		removalMu.Unlock()
		log.Printf("share(usb): CM_Register_Notification failed: CONFIGRET %d", r)
		return func() {}
	}
	return func() {
		procCMUnregisterNotification.Call(notify)
		removalMu.Lock()
		delete(removalFns, id)
		removalMu.Unlock()
	}
}
