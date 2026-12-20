//go:build !with_purego

package cronet

/*
#include <stddef.h>

typedef void (*cronet_dialer_idle_callback)(void*);
extern void cronetDialerIdleCallback(void* context);

#if defined(_WIN32)
// Published Windows natives are purego-only (no cgo linking). Keep this
// translation unit compilable and conservatively use the legacy contract.
static int cronetSetDialerIdleCallback(void* engine, void* context) {
	return 0;
}
static int cronetClearDialerIdleCallback(void* engine) {
	return 0;
}
#elif defined(__APPLE__)
extern void Cronet_Engine_SetDialerIdleCallback(
    void* engine,
    cronet_dialer_idle_callback callback,
    void* user_data) __attribute__((weak_import));
static int cronetSetDialerIdleCallback(void* engine, void* context) {
	if (Cronet_Engine_SetDialerIdleCallback == NULL) {
		return 0;
	}
	Cronet_Engine_SetDialerIdleCallback(engine, cronetDialerIdleCallback, context);
	return 1;
}
static int cronetClearDialerIdleCallback(void* engine) {
	if (Cronet_Engine_SetDialerIdleCallback == NULL) {
		return 0;
	}
	Cronet_Engine_SetDialerIdleCallback(engine, NULL, NULL);
	return 1;
}
#else
extern void Cronet_Engine_SetDialerIdleCallback(
    void* engine,
    cronet_dialer_idle_callback callback,
    void* user_data) __attribute__((weak));
static int cronetSetDialerIdleCallback(void* engine, void* context) {
	if (Cronet_Engine_SetDialerIdleCallback == NULL) {
		return 0;
	}
	Cronet_Engine_SetDialerIdleCallback(engine, cronetDialerIdleCallback, context);
	return 1;
}
static int cronetClearDialerIdleCallback(void* engine) {
	if (Cronet_Engine_SetDialerIdleCallback == NULL) {
		return 0;
	}
	Cronet_Engine_SetDialerIdleCallback(engine, NULL, NULL);
	return 1;
}
#endif
*/
import "C"

import "unsafe"

// setDialerIdleCallbackCgo uses a weak symbol reference so a new Go binding can
// still link and load against old native libraries that only implement the
// legacy blocking-wait contract. Returning false means "stay legacy".
func setDialerIdleCallbackCgo(engine, context unsafe.Pointer) bool {
	return C.cronetSetDialerIdleCallback(engine, context) != 0
}

func clearDialerIdleCallbackCgo(engine unsafe.Pointer) bool {
	return C.cronetClearDialerIdleCallback(engine) != 0
}
