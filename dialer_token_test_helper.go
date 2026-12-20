package cronet

// registeredDialerToken returns the existing generation token for an Engine
// without creating one. Tests must use this for assertions: calling
// dialerContextForEngine unconditionally would mask a missing registration by
// allocating a new token.
func registeredDialerToken(enginePtr uintptr) (uintptr, bool) {
	value, ok := engineDialerContexts.Load(enginePtr)
	if !ok {
		return 0, false
	}
	return value.(uintptr), true
}
