package capi

import (
	"runtime"
	"sync"
	"unsafe"

	"github.com/bnema/purego"
)

// Stream lifecycle calls (set_active/disconnect) mutate state owned by the
// PipeWire main loop, so they must run on that loop. PipeWire 1.6 added
// pw_loop_lock()/pw_loop_unlock() for this, but older libraries (Debian 13
// ships PipeWire 1.4.2) do not export those symbols; registering them with
// purego.RegisterLibFunc panicked while loading the library. Worse, holding
// the main-loop lock while calling pw_stream_set_active() can deadlock inside
// PipeWire's own data-loop locking when tracks switch rapidly.
//
// pw_loop_invoke(..., block=true) exists in every supported libpipewire and
// runs the callback on the loop thread (or synchronously when the loop is not
// running), which is both safe and version-independent.
type pwLoopInvokeFunc func(loop unsafe.Pointer, fn uintptr, seq uint32, data unsafe.Pointer, size uintptr, block bool, userData unsafe.Pointer) int32

type loopInvokeCall struct {
	fn  func() int32
	res int32
}

var (
	pw_loop_invoke pwLoopInvokeFunc

	loopInvokeCbOnce sync.Once
	loopInvokeCb     uintptr
)

func registerLoopLock(handle uintptr) {
	if _, err := purego.Dlsym(handle, "pw_loop_invoke"); err != nil {
		// Very old libpipewire builds may hide the symbol; fall back to the
		// direct call below rather than failing registration.
		return
	}
	// Dlsym above already proved the symbol exists: RegisterLibFunc panics on
	// a missing symbol, which is what broke Debian 13's libpipewire 1.4.2.
	purego.RegisterLibFunc(&pw_loop_invoke, handle, "pw_loop_invoke")
}

func loopInvokeCallback(_ unsafe.Pointer, _ bool, _ uint32, _ unsafe.Pointer, _ uintptr, userData unsafe.Pointer) int32 {
	call := (*loopInvokeCall)(userData)
	call.res = call.fn()
	return call.res
}

var withLoopLock = defaultWithLoopLock

func defaultWithLoopLock(loop unsafe.Pointer, fn func() int32) int32 {
	if loop == nil || pw_loop_invoke == nil {
		return fn()
	}
	loopInvokeCbOnce.Do(func() {
		loopInvokeCb = purego.NewCallback(loopInvokeCallback)
	})
	call := &loopInvokeCall{fn: fn}
	ret := pw_loop_invoke(loop, loopInvokeCb, 0, nil, 0, true, unsafe.Pointer(call))
	runtime.KeepAlive(call)
	if call.res != 0 {
		return call.res
	}
	return ret
}
