package cronet

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

var errRound9BlockedStart = errors.New("round9 blocked start failure")

// round9StaticConnector is never called: it only lets a deterministic Start
// publish the streamEngines slice without touching a native handle.
type round9StaticConnector struct{}

func (*round9StaticConnector) CreateConn(context.Context, logger.ContextLogger, bool, bool) *BidirectionalConn {
	panic("round9StaticConnector.CreateConn must not be called")
}

func waitRound9State(t *testing.T, client *NaiveClient, want clientState) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if clientState(client.state.Load()) == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("client state = %d, want %d", clientState(client.state.Load()), want)
}

// A Close which starts while Start is blocked in engine construction owns the
// transition to Closing. Start must not later publish Running/engines: when the
// barrier opens it sees the Close winner, destroys exactly what it built, and
// wakes Close only after cleanup. The cancelled constructor context must not
// let Close return early and leave an orphan engine behind.
func TestCloseDuringBlockedStartOwnsResult(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		startSucceeds bool
		wantStartErr  error
	}{
		{name: "Start_would_succeed", startSucceeds: true, wantStartErr: net.ErrClosed},
		{name: "Start_would_fail", startSucceeds: false, wantStartErr: errRound9BlockedStart},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			client := newTestClient(t, ctx)
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseStart := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseStart)
			var destroyed atomic.Int32
			client.testHooks = &naiveClientTestHooks{
				startEngine: func(Dialer, UDPDialer, M.Socksaddr) (Engine, error) {
					close(entered)
					<-release
					if testCase.startSucceeds {
						return Engine{}, nil
					}
					return Engine{}, errRound9BlockedStart
				},
				streamConnector: &round9StaticConnector{},
				destroyEngine:   func(Engine) { destroyed.Add(1) },
			}

			startResult := make(chan error, 1)
			go func() { startResult <- client.Start() }()
			waitForLifecycleSignal(t, entered, "blocked Start engine construction")

			// Cancel the client while Start is between engine creation and the
			// publication gate. Close must still wait for explicit ownership.
			cancel()
			closeResult := make(chan error, 1)
			go func() { closeResult <- client.Close() }()
			waitRound9State(t, client, clientStateClosing)

			select {
			case err := <-closeResult:
				releaseStart()
				t.Fatalf("Close returned %v before blocked Start finished; it must not abandon ownership", err)
			case <-time.After(100 * time.Millisecond):
			}
			if got := clientState(client.state.Load()); got != clientStateClosing {
				t.Fatalf("state while Close waits = %v, want Closing", got)
			}

			releaseStart()
			var startErr error
			select {
			case startErr = <-startResult:
			case <-time.After(2 * time.Second):
				t.Fatal("Start did not finish after the barrier was released")
			}
			if !errors.Is(startErr, testCase.wantStartErr) {
				t.Fatalf("Start error = %v, want %v", startErr, testCase.wantStartErr)
			}
			select {
			case closeErr := <-closeResult:
				if closeErr != nil {
					t.Fatalf("Close during blocked Start: %v", closeErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Close did not finish after Start cleaned up")
			}

			if got := clientState(client.state.Load()); got != clientStateClosed {
				t.Fatalf("final state = %v, want Closed", got)
			}
			wantDestroyed := int32(0)
			if testCase.startSucceeds {
				wantDestroyed = 1
			}
			if got := destroyed.Load(); got != wantDestroyed {
				t.Fatalf("engine destroy count = %d, want %d (the Start cleanup owner)", got, wantDestroyed)
			}
			for name, channel := range map[string]<-chan struct{}{
				"started":       client.started,
				"lifecycleDone": client.lifecycleDone,
			} {
				select {
				case <-channel:
				default:
					t.Fatalf("%s was not closed exactly once", name)
				}
			}
			if got := client.Engine(); got != (Engine{}) {
				t.Fatal("closed client still exposed a primary engine handle")
			}
			if err := client.WithEngine(func(Engine) error { return nil }); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("WithEngine after Close = %v, want net.ErrClosed", err)
			}
			if _, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("example.com", 443)); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("next DialEarly after Close = %v, want net.ErrClosed", err)
			}
			// Repeated close must not repeat the cleanup owner's Destroy or panic
			// on a second close of either lifecycle channel.
			_ = client.Close()
			if got := destroyed.Load(); got != wantDestroyed {
				t.Fatalf("repeated Close changed destroy count to %d, want %d", got, wantDestroyed)
			}
		})
	}
}

// TestBlockedStartNaturalFailureLeavesNoLeakedLifecycle pins the failure path
// without a concurrent Close: the same deferred owner closes both channels and
// a later Close is a safe no-op/ErrClosed rather than a hang.
func TestBlockedStartNaturalFailureLeavesNoLeakedLifecycle(t *testing.T) {
	client := newTestClient(t, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	var destroyed atomic.Int32
	client.testHooks = &naiveClientTestHooks{
		startEngine: func(Dialer, UDPDialer, M.Socksaddr) (Engine, error) {
			close(entered)
			<-release
			return Engine{}, errRound9BlockedStart
		},
		destroyEngine: func(Engine) { destroyed.Add(1) },
	}
	result := make(chan error, 1)
	go func() { result <- client.Start() }()
	waitForLifecycleSignal(t, entered, "natural blocked Start")
	close(release)
	if err := <-result; !errors.Is(err, errRound9BlockedStart) {
		t.Fatalf("Start error = %v", err)
	}
	if got := clientState(client.state.Load()); got != clientStateClosed {
		t.Fatalf("state after failed Start = %v, want Closed", got)
	}
	select {
	case <-client.lifecycleDone:
	default:
		t.Fatal("failed Start did not close lifecycleDone")
	}
	if destroyed.Load() != 0 {
		t.Fatalf("failed startEngine built no successful engines, cleanup count = %d", destroyed.Load())
	}
	if err := client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Close after failed Start = %v", err)
	}
}

// A raw Engine() value is a borrowed snapshot with no lifetime reference. The
// supported ownership window is WithEngine: it holds the lifecycle read guard
// that Close's destroy path must wait for, and it rejects work once Closing.
func TestWithEngineProvidesAnExplicitOwnershipWindow(t *testing.T) {
	client := newTestClient(t, nil)
	if got := client.Engine(); got != (Engine{}) {
		t.Fatal("Created client returned an Engine")
	}
	client.state.Store(uint32(clientStateRunning))
	if got := client.Engine(); got != (Engine{}) {
		t.Fatal("Running-but-empty client returned an Engine")
	}
	client.engines = []Engine{{}} // sentinel only: the callback never calls native methods

	entered := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- client.WithEngine(func(Engine) error {
			close(entered)
			<-release
			return nil
		})
	}()
	waitForLifecycleSignal(t, entered, "WithEngine callback")

	// Once Close owns the state transition, new guarded users are refused even
	// though the old callback is still inside its lease. Check this before a
	// writer is queued: RWMutex intentionally blocks new readers behind a
	// waiting writer.
	client.state.Store(uint32(clientStateClosing))
	if err := client.WithEngine(func(Engine) error { return nil }); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("WithEngine during Closing = %v, want net.ErrClosed", err)
	}
	if got := client.Engine(); got != (Engine{}) {
		t.Fatal("Closing client returned an Engine")
	}

	// The callback is protected against the writer side of lifecycleMu.
	writerDone := make(chan struct{})
	go func() {
		client.lifecycleMu.Lock()
		close(writerDone)
		client.lifecycleMu.Unlock()
	}()
	select {
	case <-writerDone:
		t.Fatal("lifecycle writer acquired the lock while WithEngine callback was active")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("WithEngine callback error: %v", err)
	}
	select {
	case <-writerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle writer stayed blocked after WithEngine returned")
	}
}

// reentrantTerminalLogger models an operator logger which synchronously calls
// Client.Close from inside OnFailed/OnCanceled. Terminal ownership must be
// released before this user code runs.
type reentrantTerminalLogger struct {
	logger.ContextLogger
	access  sync.Mutex
	calls   int
	trigger func()
}

func (l *reentrantTerminalLogger) onLog() {
	l.access.Lock()
	l.calls++
	l.access.Unlock()
	if l.trigger != nil {
		l.trigger()
	}
}

func (l *reentrantTerminalLogger) WarnContext(context.Context, ...any)  { l.onLog() }
func (l *reentrantTerminalLogger) DebugContext(context.Context, ...any) { l.onLog() }

func (l *reentrantTerminalLogger) callCount() int {
	l.access.Lock()
	defer l.access.Unlock()
	return l.calls
}

func TestTerminalCallbackLoggerMayReenterClientClose(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		trigger func(*bidirectionalHandler)
		wantErr error
		again   func(*bidirectionalHandler)
	}{
		{
			name: "OnFailed",
			trigger: func(handler *bidirectionalHandler) {
				handler.OnFailed(BidirectionalStream{}, int(NetErrorConnectionRefused))
			},
			wantErr: NetErrorConnectionRefused,
			again:   func(handler *bidirectionalHandler) { handler.OnCanceled(BidirectionalStream{}) },
		},
		{
			name:    "OnCanceled",
			trigger: func(handler *bidirectionalHandler) { handler.OnCanceled(BidirectionalStream{}) },
			wantErr: context.Canceled,
			again: func(handler *bidirectionalHandler) {
				handler.OnFailed(BidirectionalStream{}, int(NetErrorConnectionRefused))
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			client := newTestClient(t, nil)
			client.state.Store(uint32(clientStateRunning))
			conn, handler, stream := newCallbackTestConn(t)
			tracked := &trackedNaiveConn{
				NaiveConn: NewNaiveConn(context.Background(), conn, logger.NOP()),
				client:    client,
			}
			client.activeConnections.Add(1)
			conn.setOnTerminate(tracked.release)

			readResult := make(chan callbackResult, 1)
			go func() {
				n, err := conn.Read(make([]byte, 64))
				readResult <- callbackResult{n, err}
			}()
			awaitSignal(t, stream.readStarted, "pending read")
			writeResult := make(chan callbackResult, 1)
			go func() {
				n, err := conn.Write([]byte("pending write through reentrant close"))
				writeResult <- callbackResult{n, err}
			}()
			awaitSignal(t, stream.writeStarted, "pending write")

			closeEntered := make(chan struct{})
			closeReturned := make(chan error, 1)
			var closeOnce sync.Once
			logger := &reentrantTerminalLogger{ContextLogger: logger.NOP()}
			logger.trigger = func() {
				closeOnce.Do(func() {
					close(closeEntered)
					// This is a synchronous Client.Close from inside the terminal
					// callback's logger. It waits on activeConnections in doClose.
					closeReturned <- client.Close()
				})
			}
			conn.logger = logger

			callbackDone := make(chan struct{})
			go func() {
				testCase.trigger(handler)
				close(callbackDone)
			}()
			waitForLifecycleSignal(t, closeEntered, "logger entered")
			select {
			case err := <-closeReturned:
				if err != nil {
					t.Fatalf("reentrant Client.Close: %v", err)
				}
			case <-time.After(2 * time.Second):
				// Old code deadlocked before terminate, so activeConnections could
				// never release. Break that deliberately for a clean test failure.
				tracked.release()
				<-closeReturned
				<-callbackDone
				t.Fatal("terminal logger re-entering Client.Close deadlocked before terminate released activeConnections")
			}
			awaitSignal(t, callbackDone, "terminal callback return")

			for _, pending := range []struct {
				name   string
				result <-chan callbackResult
			}{
				{name: "pending read", result: readResult},
				{name: "pending write", result: writeResult},
			} {
				got := awaitCallbackResult(t, pending.result, pending.name)
				if got.n != 0 || got.err == nil {
					t.Fatalf("%s after terminal = (%d, %v), want (0, non-nil)", pending.name, got.n, got.err)
				}
				if pending.name == "pending write" && !errors.Is(got.err, testCase.wantErr) {
					t.Fatalf("pending write error = %v, want terminal error %v", got.err, testCase.wantErr)
				}
			}
			if pinnedBufferActive(&conn.readPinned) || pinnedBufferActive(&conn.writePinned) {
				t.Fatal("terminal callback/logger left an I/O pin active")
			}
			if got := stream.destroys.Load(); got != 1 {
				t.Fatalf("Destroy calls = %d, want 1", got)
			}
			if got := conn.Err(); !errors.Is(got, testCase.wantErr) {
				t.Fatalf("terminal error = %v, want %v", got, testCase.wantErr)
			}
			if got := clientState(client.state.Load()); got != clientStateClosed {
				t.Fatalf("client state after reentrant Close = %v, want Closed", got)
			}

			// A late/reentrant opposite terminal callback must be a no-op: first
			// terminal error and single ownership stay intact, no duplicate log,
			// Destroy or activeConnections release.
			testCase.again(handler)
			testCase.trigger(handler)
			if got := conn.Err(); !errors.Is(got, testCase.wantErr) {
				t.Fatalf("late terminal callback overwrote error: %v, want %v", got, testCase.wantErr)
			}
			if got := logger.callCount(); got != 1 {
				t.Fatalf("terminal logger calls = %d, want exactly 1", got)
			}
			if got := stream.destroys.Load(); got != 1 {
				t.Fatalf("Destroy calls after duplicate terminals = %d, want 1", got)
			}
			drained := make(chan struct{})
			go func() {
				client.activeConnections.Wait()
				close(drained)
			}()
			waitForLifecycleSignal(t, drained, "activeConnections drained")
			if _, err := client.DialEarly(context.Background(), M.ParseSocksaddrHostPort("example.com", 443)); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("next DialEarly after reentrant Close = %v, want net.ErrClosed", err)
			}
			if strings.Contains(conn.Err().Error(), "late") {
				t.Fatal("unexpected error corruption")
			}
		})
	}
}
