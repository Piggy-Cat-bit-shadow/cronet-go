package test

import (
	"testing"

	cronet "github.com/sagernet/cronet-go"

	"github.com/stretchr/testify/require"
)

type destroyReturnCallback struct{}

func (*destroyReturnCallback) OnStreamReady(cronet.BidirectionalStream) {}
func (*destroyReturnCallback) OnResponseHeadersReceived(cronet.BidirectionalStream, map[string]string, string) {
}
func (*destroyReturnCallback) OnReadCompleted(cronet.BidirectionalStream, int) {}
func (*destroyReturnCallback) OnWriteCompleted(cronet.BidirectionalStream)     {}
func (*destroyReturnCallback) OnResponseTrailersReceived(cronet.BidirectionalStream, map[string]string) {
}
func (*destroyReturnCallback) OnSucceeded(cronet.BidirectionalStream)   {}
func (*destroyReturnCallback) OnFailed(cronet.BidirectionalStream, int) {}
func (*destroyReturnCallback) OnCanceled(cronet.BidirectionalStream)    {}

// bidirectional_stream_destroy returns 1 after posting its deletion task. The
// Go binding must not interpret that nonzero success value as false.
func TestNativeBidirectionalStreamDestroyReturn(t *testing.T) {
	params := cronet.NewEngineParams()
	params.SetUserAgent("cronet-go review")
	defer params.Destroy()

	engine := cronet.NewEngine()
	require.Equal(t, cronet.ResultSuccess, engine.StartWithParams(params))
	defer engine.Destroy()
	defer engine.Shutdown()

	stream := engine.StreamEngine().CreateStream(&destroyReturnCallback{})
	require.True(t, stream.Destroy(), "Destroy must report that native accepted the asynchronous destroy")
}
