package capi

import (
	"testing"
	"unsafe"
)

// libpipewire 1.4.2（Debian 13）没有导出 pw_loop_lock/pw_loop_unlock；旧实现
// 在注册阶段直接 RegisterLibFunc 导致初始化 panic。默认路径现在走
// pw_loop_invoke；若连这个可选符号也缺失，应退回直接调用而不是让整个后端失败。
func TestDefaultWithLoopLockFallsBackWithoutInvoke(t *testing.T) {
	orig := pw_loop_invoke
	t.Cleanup(func() { pw_loop_invoke = orig })
	pw_loop_invoke = nil

	got := defaultWithLoopLock(unsafe.Pointer(new(byte)), func() int32 { return -7 })
	if got != -7 {
		t.Fatalf("fallback result = %d, want -7 from callback", got)
	}
}
