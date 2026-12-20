//go:build !with_purego && !race

package cronet

import "testing"

type auditEngineHandler struct{}

func (auditEngineHandler) StartWithParams(self Engine, params EngineParams) Result {
	return ResultSuccess
}
func (auditEngineHandler) StartNetLogToFile(self Engine, fileName string, logAll bool) bool {
	return false
}
func (auditEngineHandler) StopNetLog(self Engine) {}
func (auditEngineHandler) Shutdown(self Engine) Result {
	return ResultSuccess
}
func (auditEngineHandler) GetVersionString(self Engine) string    { return "audit" }
func (auditEngineHandler) GetDefaultUserAgent(self Engine) string { return "audit" }
func (auditEngineHandler) AddRequestFinishedListener(self Engine, listener URLRequestFinishedInfoListener, executor Executor) {
}
func (auditEngineHandler) RemoveRequestFinishedListener(self Engine, listener URLRequestFinishedInfoListener) {
}

func TestCoreEngineHandlerMapRemovedOnDestroy(t *testing.T) {
	engine := NewEngineWith(auditEngineHandler{})
	engineHandlerAccess.RLock()
	_, present := engineHandlerMap[engine.ptr]
	engineHandlerAccess.RUnlock()
	if !present {
		t.Fatal("NewEngineWith did not register its handler")
	}
	engine.Destroy()
	engineHandlerAccess.RLock()
	_, present = engineHandlerMap[engine.ptr]
	engineHandlerAccess.RUnlock()
	if present {
		t.Fatal("Engine.Destroy left the mock handler in the process-wide map")
	}
}
