//go:build with_purego

package cronet

import (
	"sync"
	"unsafe"

	"github.com/sagernet/cronet-go/internal/cronet"

	"github.com/ebitengine/purego"
)

var (
	dialerAccess        sync.RWMutex
	dialerMap           = make(map[uintptr]Dialer)
	udpDialerAccess     sync.RWMutex
	udpDialerMap        = make(map[uintptr]UDPDialer)
	dialerCallback      uintptr
	udpDialerCallback   uintptr
	socketCloseCallback uintptr
	dialerIdleCallback  uintptr

	// Test-only regression hook: legacy callers are represented by not
	// installing the idle callback at all.
	disableDialerIdleRegistrationForTesting bool
)

func init() {
	dialerCallback = purego.NewCallback(func(context uintptr, address uintptr, port uint16) int {
		dialerAccess.RLock()
		dialer, ok := dialerMap[context]
		dialerAccess.RUnlock()
		if !ok {
			return -104 // ERR_CONNECTION_FAILED
		}
		return dialer(cronet.GoString(address), port)
	})

	udpDialerCallback = purego.NewCallback(func(context uintptr, address uintptr, port uint16, outLocalAddress uintptr, outLocalPort uintptr, outSocketID uintptr) int {
		udpDialerAccess.RLock()
		dialer, ok := udpDialerMap[context]
		udpDialerAccess.RUnlock()
		if !ok {
			return -104 // ERR_CONNECTION_FAILED
		}
		fd, localAddress, localPort, onClose := dialer(cronet.GoString(address), port)
		*(*uint64)(unsafe.Pointer(outSocketID)) = registerSocketClose(onClose)

		// Write output parameters using unsafe
		if outLocalAddress != 0 && localAddress != "" && len(localAddress) < dialerLocalAddressCapacity {
			localAddressBytes := []byte(localAddress)
			for i, b := range localAddressBytes {
				*(*byte)(unsafe.Add(unsafe.Pointer(outLocalAddress), i)) = b
			}
			// Null terminator
			*(*byte)(unsafe.Add(unsafe.Pointer(outLocalAddress), len(localAddressBytes))) = 0
		}
		if outLocalPort != 0 {
			*(*uint16)(unsafe.Pointer(outLocalPort)) = localPort
		}

		return fd
	})
	socketCloseCallback = purego.NewCallback(func(socketID uint64) uintptr {
		notifySocketClose(socketID)
		return 0
	})
	// Switches the native factory to the bounded-teardown contract. The Go
	// maps are already retired by token before native Destroy, so this callback
	// only acknowledges that no dialer callback can run any more.
	dialerIdleCallback = purego.NewCallback(func(context uintptr) uintptr {
		return 0
	})
}

func NewEngine() Engine {
	return Engine{cronet.EngineCreate()}
}

func (e Engine) Destroy() {
	// Unregister this generation's dialer entries before the native address
	// can be reused by a new Engine. Never clean up pointer-keyed state after
	// EngineDestroy: another engine may already own that address.
	unregisterEngineDialers(e.ptr)
	cronet.EngineDestroy(e.ptr)
}

// StartWithParams starts Engine using given |params|. The engine must be started once
// and only once before other methods can be used.
func (e Engine) StartWithParams(params EngineParams) Result {
	return Result(cronet.EngineStartWithParams(e.ptr, params.ptr))
}

// StartNetLogToFile starts NetLog logging to a file. The NetLog will contain events emitted
// by all live Engines. The NetLog is useful for debugging.
// The file can be viewed using a Chrome browser navigated to
// chrome://net-internals/#import
// Returns |true| if netlog has started successfully, |false| otherwise.
// @param fileName the complete file path. It must not be empty. If the file
//
//	exists, it is truncated before starting. If actively logging,
//	this method is ignored.
//
// @param logAll to include basic events, user cookies,
//
//	credentials and all transferred bytes in the log. This option presents
//	a privacy risk, since it exposes the user's credentials, and should
//	only be used with the user's consent and in situations where the log
//	won't be public. false to just include basic events.
func (e Engine) StartNetLogToFile(fileName string, logAll bool) bool {
	return cronet.EngineStartNetLogToFile(e.ptr, fileName, logAll)
}

// StopNetLog Stops NetLog logging and flushes file to disk. If a logging session is
// not in progress, this call is ignored. This method blocks until the log is
// closed to ensure that log file is complete and available.
func (e Engine) StopNetLog() {
	cronet.EngineStopNetLog(e.ptr)
}

// Shutdown shuts down the Engine if there are no active requests,
// otherwise returns a failure Result.
//
// Cannot be called on network thread - the thread Cronet calls into
// Executor on (which is different from the thread the Executor invokes
// callbacks on). This method blocks until all the Engine's resources have
// been cleaned up.
func (e Engine) Shutdown() Result {
	return Result(cronet.EngineShutdown(e.ptr))
}

// Version returns a human-readable version string of the engine.
func (e Engine) Version() string {
	return cronet.EngineGetVersionString(e.ptr)
}

// DefaultUserAgent Returns default human-readable version string of the engine. Can be used
// before StartWithParams() is called.
func (e Engine) DefaultUserAgent() string {
	return cronet.EngineGetDefaultUserAgent(e.ptr)
}

// AddRequestFinishListener registers a listener that gets called at the end of each request.
//
// The listener is called on Executor.
//
// The listener is called before URLRequestCallbackHandler.OnCanceled(),
// URLRequestCallbackHandler.OnFailed() or
// URLRequestCallbackHandler.OnSucceeded() is called -- note that if Executor
// runs the listener asynchronously, the actual call to the listener
// may happen after a URLRequestCallbackHandler method is called.
//
// Listeners are only guaranteed to be called for requests that are started
// after the listener is added.
//
// Ownership is **not** taken for listener or Executor.
//
// Assuming the listener won't run again (there are no pending requests with
// the listener attached, either via Engine or UrlRequest),
// the app may destroy it once its OnRequestFinished() has started,
// even inside that method.
//
// Similarly, the app may destroy executor in or after OnRequestFinished()}.
//
// It's also OK to destroy executor in or after one of
// URLRequestCallbackHandler.OnCanceled(), URLRequestCallbackHandler.OnFailed() or
// URLRequestCallbackHandler.OnSucceeded().
//
// Of course, both of these are only true if listener won't run again
// and executor isn't being used for anything else that might start
// running in the future.
//
// @param listener the listener for finished requests.
// @param executor the executor upon which to run listener.
func (e Engine) AddRequestFinishListener(listener URLRequestFinishedInfoListener, executor Executor) {
	cronet.EngineAddRequestFinishedListener(e.ptr, listener.ptr, executor.ptr)
}

// RemoveRequestFinishListener unregisters a RequestFinishedInfoListener,
// including its association with its registered Executor.
func (e Engine) RemoveRequestFinishListener(listener URLRequestFinishedInfoListener) {
	cronet.EngineRemoveRequestFinishedListener(e.ptr, listener.ptr)
}

func (e Engine) SetClientContext(context unsafe.Pointer) {
	cronet.EngineSetClientContext(e.ptr, uintptr(context))
}

func (e Engine) ClientContext() unsafe.Pointer {
	return unsafe.Pointer(cronet.EngineGetClientContext(e.ptr))
}

// SetTrustedRootCertificates sets custom trusted root certificates for this engine.
// Must be called before StartWithParams().
// pemRootCerts should be PEM-formatted certificates (can contain multiple certificates).
// Returns true if the certificates were successfully set, false if parsing failed.
func (e Engine) SetTrustedRootCertificates(pemRootCerts string) bool {
	certVerifier := cronet.CreateCertVerifierWithRootCerts(pemRootCerts)
	if certVerifier == 0 {
		return false
	}
	cronet.EngineSetMockCertVerifierForTesting(e.ptr, certVerifier)
	return true
}

// CloseAllConnections closes all connections managed by the engine's network session.
// This includes socket pools, HTTP stream pool, SPDY session pool, and QUIC session pool.
// Useful for releasing connection-related memory or speeding up engine shutdown.
func (e Engine) CloseAllConnections() {
	cronet.EngineCloseAllConnections(e.ptr)
}

// SetDialer sets a custom dialer for TCP connections.
// When set, the engine will use this callback to establish TCP connections
// instead of the default system socket API.
// Must be called before StartWithParams().
// Pass nil to disable custom dialing.
func (e Engine) SetDialer(dialer Dialer) {
	if dialer == nil {
		cronet.EngineSetDialer(e.ptr, 0, 0)
		if context, ok := engineDialerContexts.Load(e.ptr); ok {
			dialerAccess.Lock()
			delete(dialerMap, context.(uintptr))
			dialerAccess.Unlock()
		}
		return
	}
	context := dialerContextForEngine(e.ptr)
	dialerAccess.Lock()
	dialerMap[context] = dialer
	dialerAccess.Unlock()
	cronet.EngineSetDialer(e.ptr, dialerCallback, context)
	if !disableDialerIdleRegistrationForTesting {
		cronet.EngineSetDialerIdleCallback(e.ptr, dialerIdleCallback, context)
	}
}

// SetUDPDialer sets a custom dialer for UDP sockets.
// When set, the engine will use this callback to create UDP sockets instead of
// the default system socket API.
// Must be called before StartWithParams().
// Pass nil to disable custom dialing.
func (e Engine) SetUDPDialer(dialer UDPDialer) {
	if dialer == nil {
		cronet.EngineSetUdpDialer(e.ptr, 0, 0, 0)
		if context, ok := engineDialerContexts.Load(e.ptr); ok {
			udpDialerAccess.Lock()
			delete(udpDialerMap, context.(uintptr))
			udpDialerAccess.Unlock()
		}
		return
	}
	context := dialerContextForEngine(e.ptr)
	udpDialerAccess.Lock()
	udpDialerMap[context] = dialer
	udpDialerAccess.Unlock()
	cronet.EngineSetUdpDialer(e.ptr, udpDialerCallback, context, socketCloseCallback)
	if !disableDialerIdleRegistrationForTesting {
		cronet.EngineSetDialerIdleCallback(e.ptr, dialerIdleCallback, context)
	}
}
