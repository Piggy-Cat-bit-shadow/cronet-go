//go:build with_purego && windows && amd64

// Opt-in Windows-native lifecycle sampling. It uses the production E865 purego
// DLL and reports real WorkingSet / PrivateUsage (the Go equivalent of the
// .NET Process.WorkingSet64 / PrivateMemorySize64 counters), GC heap size,
// goroutine count, native handle count and native thread count per round.
//
//	$env:CRONET_AUDIT_DLL = "...\libcronet.dll"
//	$env:CRONET_AUDIT_SOAK = "1"
//	go test -tags with_purego -run TestAuditNativeMemorySoak -v -count=1 -timeout 30m .
//
// Optional: CRONET_AUDIT_ROUNDS (default 10), CRONET_AUDIT_ITERS (default 2).
//
// This is a bounded, small-scale soak (tens of engine lifecycles, seconds to a
// few minutes). It is evidence about growth trends in this process, not a
// claim about hours/days of production usage or about other devices.

package cronet

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	mDNS "github.com/miekg/dns"
	M "github.com/sagernet/sing/common/metadata"
	"golang.org/x/sys/windows"
)

var (
	auditKernel32                 = windows.NewLazySystemDLL("kernel32.dll")
	auditPsapi                    = windows.NewLazySystemDLL("psapi.dll")
	auditProcGetProcessHandleCnt  = auditKernel32.NewProc("GetProcessHandleCount")
	auditProcGetProcessMemoryInfo = auditPsapi.NewProc("GetProcessMemoryInfo")
)

type auditProcessMemoryCountersEx struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

func auditReadProcessMemory(t *testing.T) (workingSetBytes, privateBytes uint64) {
	t.Helper()
	var counters auditProcessMemoryCountersEx
	counters.Cb = uint32(unsafe.Sizeof(counters))
	ok, _, callErr := auditProcGetProcessMemoryInfo.Call(
		uintptr(windows.CurrentProcess()),
		uintptr(unsafe.Pointer(&counters)),
		uintptr(counters.Cb),
	)
	if ok == 0 {
		t.Fatalf("GetProcessMemoryInfo: %v", callErr)
	}
	return uint64(counters.WorkingSetSize), uint64(counters.PrivateUsage)
}

func auditReadHandleCount(t *testing.T) uint32 {
	t.Helper()
	var count uint32
	ok, _, callErr := auditProcGetProcessHandleCnt.Call(
		uintptr(windows.CurrentProcess()),
		uintptr(unsafe.Pointer(&count)),
	)
	if ok == 0 {
		t.Fatalf("GetProcessHandleCount: %v", callErr)
	}
	return count
}

func auditReadThreadCount(t *testing.T) int {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		t.Fatalf("CreateToolhelp32Snapshot: %v", err)
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	pid := windows.GetCurrentProcessId()
	count := 0
	err = windows.Thread32First(snapshot, &entry)
	for err == nil {
		if entry.OwnerProcessID == pid {
			count++
		}
		err = windows.Thread32Next(snapshot, &entry)
	}
	return count
}

type auditProcessSample struct {
	Elapsed    time.Duration
	WorkingSet uint64
	Private    uint64
	HeapAlloc  uint64
	HeapInuse  uint64
	Sys        uint64
	Goroutines int
	Handles    uint32
	Threads    int
	Registries auditRegistryCounts
}

func auditSampleNow(t *testing.T) auditProcessSample {
	t.Helper()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	workingSet, private := auditReadProcessMemory(t)
	return auditProcessSample{
		WorkingSet: workingSet,
		Private:    private,
		HeapAlloc:  stats.HeapAlloc,
		HeapInuse:  stats.HeapInuse,
		Sys:        stats.Sys,
		Goroutines: runtime.NumGoroutine(),
		Handles:    auditReadHandleCount(t),
		Threads:    auditReadThreadCount(t),
		Registries: auditRegistryCountsNow(),
	}
}

func miB(bytes uint64) float64 { return float64(bytes) / (1024 * 1024) }

func (s auditProcessSample) String() string {
	return fmt.Sprintf("elapsed=%.2fs wsMiB=%.2f privateMiB=%.2f heapAllocMiB=%.2f heapInuseMiB=%.2f sysMiB=%.2f goroutines=%d handles=%d threads=%d regs=[%s]",
		s.Elapsed.Seconds(), miB(s.WorkingSet), miB(s.Private), miB(s.HeapAlloc), miB(s.HeapInuse),
		miB(s.Sys), s.Goroutines, s.Handles, s.Threads, s.Registries)
}

func auditEnvPositiveInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

// auditRunIteration is one engine lifecycle with one real loopback request and
// one bidirectional-stream handle create/destroy. It also leaves a non-trivial
// handler closure in the request-callback registry long enough to be
// observable: a missed deletion here grows one entry per iteration.
func auditRunIteration(t *testing.T, url string) {
	t.Helper()
	engine := auditStartEngine(t)
	executor := auditNewGoExecutor()
	tracker := &auditHTTPTracker{done: make(chan struct{})}
	callback := NewURLRequestCallback(tracker)
	request := auditStartGET(t, engine, url, callback, executor)
	auditWaitTracker(t, tracker, 15*time.Second, "soak request")
	tracker.mu.Lock()
	ok, status, body := tracker.succeeded, tracker.status, len(tracker.body)
	tracker.mu.Unlock()
	if !ok || status != 200 || body == 0 {
		t.Fatalf("soak request: succeeded=%v status=%d body=%d bytes", ok, status, body)
	}
	request.Destroy()
	callback.Destroy()

	stream := engine.StreamEngine().CreateStream(&auditNoopBidirectionalStreamCallback{})
	if !stream.Destroy() {
		t.Fatal("bidirectional_stream_destroy reported failure")
	}
	executor.Destroy()
	auditStopEngine(engine)
}

func auditRunParallelPair(t *testing.T, url string) {
	t.Helper()
	engineA := auditStartEngine(t)
	engineB := auditStartEngine(t)
	executorA := auditNewGoExecutor()
	executorB := auditNewGoExecutor()
	trackerA := &auditHTTPTracker{done: make(chan struct{})}
	trackerB := &auditHTTPTracker{done: make(chan struct{})}
	callbackA := NewURLRequestCallback(trackerA)
	callbackB := NewURLRequestCallback(trackerB)
	requestA := auditStartGET(t, engineA, url+"?engine=a", callbackA, executorA)
	requestB := auditStartGET(t, engineB, url+"?engine=b", callbackB, executorB)
	auditWaitTracker(t, trackerA, 15*time.Second, "parallel soak request A")
	auditWaitTracker(t, trackerB, 15*time.Second, "parallel soak request B")
	requestA.Destroy()
	requestB.Destroy()
	callbackA.Destroy()
	callbackB.Destroy()
	executorA.Destroy()
	executorB.Destroy()
	auditStopEngine(engineA)
	auditStopEngine(engineB)
}

func auditRunClientCycle(t *testing.T) {
	t.Helper()
	client, err := NewNaiveClient(NaiveClientOptions{
		ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", 1),
		ServerName:    "localhost",
		DNSResolver: func(context.Context, *mDNS.Msg) *mDNS.Msg {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewNaiveClient: %v", err)
	}
	if err := client.Start(); err != nil {
		t.Fatalf("NaiveClient.Start: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("NaiveClient.Close: %v", err)
	}
}

// TestAuditEngineUnloadTracksProcessGlobalState samples the same process
// before any engine is created, while engines are alive, and after every
// engine was shut down and destroyed. It documents the baseline that remains
// after the first engine (the process-global Chromium thread pool / init task
// runner) and whether a second engine leaves additional threads behind.
func TestAuditEngineUnloadTracksProcessGlobalState(t *testing.T) {
	auditRequireDLL(t)
	started := time.Now()
	baseline := auditRegistryCountsNow()

	initial := auditSampleNow(t)
	initial.Elapsed = time.Since(started)
	t.Logf("AUDITLIFE phase=library-loaded %s", initial)

	engine := auditStartEngine(t)
	live := auditSampleNow(t)
	live.Elapsed = time.Since(started)
	t.Logf("AUDITLIFE phase=engine-live %s", live)
	auditStopEngine(engine)
	time.Sleep(500 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	afterFirst := auditSampleNow(t)
	afterFirst.Elapsed = time.Since(started)
	t.Logf("AUDITLIFE phase=first-engine-stopped %s", afterFirst)

	engine = auditStartEngine(t)
	live2 := auditSampleNow(t)
	live2.Elapsed = time.Since(started)
	t.Logf("AUDITLIFE phase=second-engine-live %s", live2)
	auditStopEngine(engine)
	time.Sleep(500 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	afterSecond := auditSampleNow(t)
	afterSecond.Elapsed = time.Since(started)
	t.Logf("AUDITLIFE phase=second-engine-stopped %s", afterSecond)

	if got := auditRegistryCountsNow(); got != baseline {
		t.Fatalf("registries after engine unload: %s, want %s", got, baseline)
	}
	if afterFirst.Threads < initial.Threads {
		t.Logf("note: thread count did not increase after global init (before=%d after=%d)", initial.Threads, afterFirst.Threads)
	}
	t.Logf("AUDITLIFE after-first-vs-initial: threads=%+d handles=%+d privateMiB=%+.2f wsMiB=%+.2f",
		afterFirst.Threads-initial.Threads, int64(afterFirst.Handles)-int64(initial.Handles),
		miB(afterFirst.Private)-miB(initial.Private), miB(afterFirst.WorkingSet)-miB(initial.WorkingSet))
	t.Logf("AUDITLIFE after-second-vs-after-first: threads=%+d handles=%+d privateMiB=%+.2f wsMiB=%+.2f",
		afterSecond.Threads-afterFirst.Threads, int64(afterSecond.Handles)-int64(afterFirst.Handles),
		miB(afterSecond.Private)-miB(afterFirst.Private), miB(afterSecond.WorkingSet)-miB(afterFirst.WorkingSet))
}

// TestAuditNativeMemorySoak runs bounded lifecycle rounds against the
// production DLL. Each round does real local HTTP requests, stream handle
// lifetimes, parallel two-engine requests, and a NaiveClient Start/Close.
// After every round it runs two GCs + FreeOSMemory and prints one AUDITSOAK
// row with memory, goroutine, handle, thread and registry measurements.
func TestAuditNativeMemorySoak(t *testing.T) {
	if os.Getenv("CRONET_AUDIT_SOAK") != "1" {
		t.Skip("CRONET_AUDIT_SOAK=1 is not set")
	}
	auditRequireDLL(t)
	rounds := auditEnvPositiveInt("CRONET_AUDIT_ROUNDS", 10)
	iterations := auditEnvPositiveInt("CRONET_AUDIT_ITERS", 2)

	body := strings.Repeat("cronet-go soak payload ", 256) // 5.5 KiB
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	started := time.Now()
	initial := auditSampleNow(t)
	initial.Elapsed = time.Since(started)
	t.Logf("AUDITSOAK round=0 phase=library-loaded %s", initial)

	// Warm-up initializes process-global Chromium state (thread pool, NetLog,
	// default task runner). It is measured separately from the round trend.
	auditRunIteration(t, server.URL)
	time.Sleep(500 * time.Millisecond)
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	time.Sleep(250 * time.Millisecond)
	warmup := auditSampleNow(t)
	warmup.Elapsed = time.Since(started)
	t.Logf("AUDITSOAK round=0 phase=warmup-settled %s", warmup)

	var samples []auditProcessSample
	requests := 0
	streams := 0
	clients := 0
	for round := 1; round <= rounds; round++ {
		for i := 0; i < iterations; i++ {
			auditRunIteration(t, server.URL)
			requests++
			streams++
		}
		auditRunParallelPair(t, server.URL)
		requests += 2
		auditRunClientCycle(t)
		clients++

		time.Sleep(250 * time.Millisecond)
		runtime.GC()
		runtime.GC()
		debug.FreeOSMemory()
		time.Sleep(250 * time.Millisecond)
		sample := auditSampleNow(t)
		sample.Elapsed = time.Since(started)
		samples = append(samples, sample)
		t.Logf("AUDITSOAK round=%d iterations=%d requests=%d streams=%d clients=%d %s",
			round, iterations, requests, streams, clients, sample)
		if sample.Registries != (auditRegistryCounts{}) {
			t.Fatalf("round %d leaked registry entries: %s", round, sample.Registries)
		}
	}

	first, last := samples[0], samples[len(samples)-1]
	t.Logf("AUDITSOAK summary rounds=%d iterationsPerRound=%d requests=%d streams=%d clients=%d firstPrivateMiB=%.2f lastPrivateMiB=%.2f deltaPrivateMiB=%+.2f firstWsMiB=%.2f lastWsMiB=%.2f deltaWsMiB=%+.2f firstHeapAllocMiB=%.2f lastHeapAllocMiB=%.2f firstThreads=%d lastThreads=%d firstHandles=%d lastHandles=%d",
		rounds, iterations, requests, streams, clients,
		miB(first.Private), miB(last.Private), miB(last.Private)-miB(first.Private),
		miB(first.WorkingSet), miB(last.WorkingSet), miB(last.WorkingSet)-miB(first.WorkingSet),
		miB(first.HeapAlloc), miB(last.HeapAlloc), first.Threads, last.Threads, first.Handles, last.Handles)
	var sum float64
	minPrivate, maxPrivate := first.Private, first.Private
	for _, s := range samples {
		sum += miB(s.Private)
		if s.Private < minPrivate {
			minPrivate = s.Private
		}
		if s.Private > maxPrivate {
			maxPrivate = s.Private
		}
	}
	t.Logf("AUDITSOAK privateMiB min=%.2f mean=%.2f max=%.2f spread=%.2f",
		miB(minPrivate), sum/float64(len(samples)), miB(maxPrivate), miB(maxPrivate-minPrivate))
}
