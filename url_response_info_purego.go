//go:build with_purego

package cronet

import (
	"github.com/sagernet/cronet-go/internal/cronet"
)

func NewURLResponseInfo() URLResponseInfo {
	return URLResponseInfo{cronet.UrlResponseInfoCreate()}
}

func (i URLResponseInfo) Destroy() {
	cronet.UrlResponseInfoDestroy(i.ptr)
}

func (i URLResponseInfo) URL() string {
	return cronet.UrlResponseInfoUrlGet(i.ptr)
}

func (i URLResponseInfo) URLChainSize() int {
	return int(cronet.UrlResponseInfoUrlChainSize(i.ptr))
}

func (i URLResponseInfo) URLChainAt(index int) string {
	return cronet.UrlResponseInfoUrlChainAt(i.ptr, uint32(index))
}

func (i URLResponseInfo) StatusCode() int {
	return int(cronet.UrlResponseInfoHttpStatusCodeGet(i.ptr))
}

func (i URLResponseInfo) StatusText() string {
	return cronet.UrlResponseInfoHttpStatusTextGet(i.ptr)
}

func (i URLResponseInfo) HeaderSize() int {
	return int(cronet.UrlResponseInfoAllHeadersListSize(i.ptr))
}

func (i URLResponseInfo) HeaderAt(index int) HTTPHeader {
	return HTTPHeader{cronet.UrlResponseInfoAllHeadersListAt(i.ptr, uint32(index))}
}

func (i URLResponseInfo) Cached() bool {
	return cronet.UrlResponseInfoWasCachedGet(i.ptr)
}

func (i URLResponseInfo) NegotiatedProtocol() string {
	return cronet.UrlResponseInfoNegotiatedProtocolGet(i.ptr)
}

func (i URLResponseInfo) ProxyServer() string {
	return cronet.UrlResponseInfoProxyServerGet(i.ptr)
}

func (i URLResponseInfo) ReceivedByteCount() int64 {
	return cronet.UrlResponseInfoReceivedByteCountGet(i.ptr)
}

func (i URLResponseInfo) SetURL(url string) {
	cronet.UrlResponseInfoUrlSet(i.ptr, url)
}

func (i URLResponseInfo) AddURLChain(url string) {
	cronet.UrlResponseInfoUrlChainAdd(i.ptr, url)
}

func (i URLResponseInfo) ClearURLChain() {
	cronet.UrlResponseInfoUrlChainClear(i.ptr)
}

func (i URLResponseInfo) SetStatusCode(code int32) {
	cronet.UrlResponseInfoHttpStatusCodeSet(i.ptr, code)
}

func (i URLResponseInfo) SetStatusText(text string) {
	cronet.UrlResponseInfoHttpStatusTextSet(i.ptr, text)
}

func (i URLResponseInfo) AddHeader(header HTTPHeader) {
	cronet.UrlResponseInfoAllHeadersListAdd(i.ptr, header.ptr)
}

func (i URLResponseInfo) ClearHeaders() {
	cronet.UrlResponseInfoAllHeadersListClear(i.ptr)
}

func (i URLResponseInfo) SetCached(cached bool) {
	cronet.UrlResponseInfoWasCachedSet(i.ptr, cached)
}

func (i URLResponseInfo) SetNegotiatedProtocol(protocol string) {
	cronet.UrlResponseInfoNegotiatedProtocolSet(i.ptr, protocol)
}

func (i URLResponseInfo) SetProxyServer(proxy string) {
	cronet.UrlResponseInfoProxyServerSet(i.ptr, proxy)
}

func (i URLResponseInfo) SetReceivedByteCount(count int64) {
	cronet.UrlResponseInfoReceivedByteCountSet(i.ptr, count)
}
