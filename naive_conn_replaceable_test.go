package cronet

import (
	"bytes"
	"io"
	"net"
	"testing"
)

// naiveReplaceableProbeConn adapts an in-memory byte stream to the net.Conn
// embedded by naiveConn. Only the read path is exercised.
type naiveReplaceableProbeConn struct {
	net.Conn
	reader io.Reader
}

func (c *naiveReplaceableProbeConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

// newNaiveReplaceableProbe builds a stream with exactly paddingCount padded
// frames, each carrying one payload byte and non-zero trailing padding, followed
// by raw application data after the padding window.
func newNaiveReplaceableProbe(t *testing.T) (*naiveConn, []byte) {
	t.Helper()
	var wire []byte
	var want []byte
	for frame := 0; frame < paddingCount; frame++ {
		payload := []byte{byte('a' + frame)}
		paddingSize := frame + 1
		wire = append(wire, 0, byte(len(payload)), byte(paddingSize))
		wire = append(wire, payload...)
		wire = append(wire, bytes.Repeat([]byte{byte(0x80 + frame)}, paddingSize)...)
		want = append(want, payload...)
	}
	tail := []byte("raw after the padding window")
	wire = append(wire, tail...)
	want = append(want, tail...)

	conn := &naiveConn{Conn: &naiveReplaceableProbeConn{reader: bytes.NewReader(wire)}}
	return conn, want
}

// The eighth padded Read closes the padding window by incrementing readPadding
// to paddingCount, but its trailing padding is still unread. Exposing the
// connection as replaceable at that point lets an unwrap skip the wrapper that
// would consume that padding, so the next raw Read returns padding as data.
func TestNaiveReaderReplaceableWaitsForTrailingPadding(t *testing.T) {
	conn, _ := newNaiveReplaceableProbe(t)
	buffer := make([]byte, 64)
	for frame := 0; frame < paddingCount; frame++ {
		n, err := conn.Read(buffer)
		if err != nil {
			t.Fatalf("frame %d/%d Read: %v", frame+1, paddingCount, err)
		}
		if n != 1 {
			t.Fatalf("frame %d/%d Read returned %d bytes, want 1", frame+1, paddingCount, n)
		}
		if conn.ReaderReplaceable() {
			t.Fatalf("after frame %d/%d Read returned its payload: paddingRemaining=%d, ReaderReplaceable()=true, want false until the trailing padding is consumed",
				frame+1, paddingCount, conn.paddingRemaining)
		}
	}
	if conn.paddingRemaining == 0 {
		t.Fatal("test setup: the eighth frame left no trailing padding")
	}
}

// A caller that honours ReaderReplaceable must still receive the raw bytes
// after a fully drained eighth padded frame. The following Read has to consume
// the eighth frame's padding before it returns that raw data.
func TestNaiveReadAfterEighthFrameConsumesPaddingThenBecomesReplaceable(t *testing.T) {
	conn, want := newNaiveReplaceableProbe(t)
	buffer := make([]byte, 64)
	got := make([]byte, 0, len(want))
	for frame := 0; frame < paddingCount; frame++ {
		n, err := conn.Read(buffer)
		if err != nil {
			t.Fatalf("frame %d/%d Read: %v", frame+1, paddingCount, err)
		}
		got = append(got, buffer[:n]...)
	}
	if conn.paddingRemaining == 0 {
		t.Fatal("test setup: the eighth frame left no trailing padding")
	}

	n, err := conn.Read(buffer)
	if err != nil {
		t.Fatalf("Read after the padding window: %v", err)
	}
	got = append(got, buffer[:n]...)
	if !bytes.Equal(got, want) {
		t.Fatalf("decoded %q, want %q: trailing padding was not consumed before raw data", got, want)
	}
	if conn.paddingRemaining != 0 {
		t.Fatalf("paddingRemaining after the first raw Read = %d, want 0", conn.paddingRemaining)
	}
	if !conn.ReaderReplaceable() {
		t.Fatal("ReaderReplaceable() = false after the trailing padding was consumed, want true")
	}
}
