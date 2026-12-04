package helps

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type cacheKey struct {
	scope string
	proxy string
}

func TestTransportCacheReusesEntriesPerKey(t *testing.T) {
	cache := NewTransportCache[cacheKey](8)

	builds := 0
	build := func() (*http.Transport, error) {
		builds++
		return &http.Transport{}, nil
	}

	first, errFirst := cache.Get(cacheKey{"auth-a", "p1"}, build)
	if errFirst != nil {
		t.Fatalf("Get() error = %v", errFirst)
	}
	second, errSecond := cache.Get(cacheKey{"auth-a", "p1"}, build)
	if errSecond != nil {
		t.Fatalf("Get() second error = %v", errSecond)
	}
	if first == nil || first != second {
		t.Fatalf("expected one cached transport, got %p and %p", first, second)
	}
	if builds != 1 {
		t.Fatalf("build called %d times, want 1", builds)
	}

	otherProxy, _ := cache.Get(cacheKey{"auth-a", "p2"}, build)
	if otherProxy == first {
		t.Fatal("distinct proxies must not share a transport")
	}
	otherScope, _ := cache.Get(cacheKey{"auth-b", "p1"}, build)
	if otherScope == first {
		t.Fatal("distinct credential scopes must not share a transport")
	}
	if got := cache.Len(); got != 3 {
		t.Fatalf("cache Len() = %d, want 3", got)
	}
}

// TestTransportCacheBoundsEntries is the regression test for unbounded pool growth:
// every cached transport owns a connection pool, so churning keys must evict.
func TestTransportCacheBoundsEntries(t *testing.T) {
	const capacity = 4
	cache := NewTransportCache[cacheKey](capacity)

	for i := 0; i < 100; i++ {
		key := cacheKey{"auth", string(rune('a' + i%97))}
		if _, err := cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil }); err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if got := cache.Len(); got > capacity {
			t.Fatalf("cache grew to %d entries, want at most %d", got, capacity)
		}
	}
}

// TestTransportCacheEvictsLeastRecentlyUsed proves recency is honoured, so a hot
// credential is not evicted by a burst of one-off keys.
func TestTransportCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache := NewTransportCache[cacheKey](2)
	build := func() (*http.Transport, error) { return &http.Transport{}, nil }

	hot, _ := cache.Get(cacheKey{"hot", ""}, build)
	cache.Get(cacheKey{"cold", ""}, build)
	// Touch hot so cold becomes the least recently used entry.
	if again, _ := cache.Get(cacheKey{"hot", ""}, build); again != hot {
		t.Fatal("expected the hot entry to still be cached")
	}
	cache.Get(cacheKey{"new", ""}, build)

	if again, _ := cache.Get(cacheKey{"hot", ""}, build); again != hot {
		t.Fatal("the most recently used entry must survive eviction")
	}
}

// TestTransportCacheDoesNotCacheBuildFailures ensures a transient failure neither
// occupies a cache slot nor becomes permanent.
func TestTransportCacheDoesNotCacheBuildFailures(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	key := cacheKey{"auth", "broken"}

	if _, err := cache.Get(key, func() (*http.Transport, error) { return nil, errors.New("boom") }); err == nil {
		t.Fatal("expected the build error to be propagated")
	}
	if got := cache.Len(); got != 0 {
		t.Fatalf("a failed build must not occupy a cache slot, Len() = %d", got)
	}
	// A build returning (nil, nil) must be reported rather than cached as usable.
	if _, err := cache.Get(key, func() (*http.Transport, error) { return nil, nil }); err == nil {
		t.Fatal("expected an error when build returns no transport")
	}

	transport, err := cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil })
	if err != nil || transport == nil {
		t.Fatalf("retry after failure must succeed, got (%p, %v)", transport, err)
	}
}

func TestTransportCacheConcurrentCallersShareOneInstance(t *testing.T) {
	cache := NewTransportCache[cacheKey](8)
	key := cacheKey{"auth-concurrent", "socks5://127.0.0.1:1080"}

	const callers = 32
	results := make([]*http.Transport, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(index int) {
			defer wg.Done()
			results[index], _ = cache.Get(key, func() (*http.Transport, error) { return &http.Transport{}, nil })
		}(i)
	}
	wg.Wait()

	for i := 1; i < callers; i++ {
		if results[i] != results[0] {
			t.Fatalf("caller %d observed a different transport (%p vs %p)", i, results[i], results[0])
		}
	}
}

func TestTransportCachePurgeAndNilSafety(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	build := func() (*http.Transport, error) { return &http.Transport{}, nil }
	cache.Get(cacheKey{"a", ""}, build)
	cache.Get(cacheKey{"b", ""}, build)
	if got := cache.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
	cache.Purge()
	if got := cache.Len(); got != 0 {
		t.Fatalf("Len() after Purge() = %d, want 0", got)
	}
	// The cache stays usable after a purge.
	if transport, err := cache.Get(cacheKey{"a", ""}, build); err != nil || transport == nil {
		t.Fatalf("Get() after Purge() = (%p, %v)", transport, err)
	}

	var nilCache *TransportCache[cacheKey]
	if _, err := nilCache.Get(cacheKey{}, build); err == nil {
		t.Fatal("expected an error from a nil cache")
	}
	if got := nilCache.Len(); got != 0 {
		t.Fatalf("nil cache Len() = %d, want 0", got)
	}
	nilCache.Purge() // must not panic

	if _, err := cache.Get(cacheKey{"nil-build", ""}, nil); err == nil {
		t.Fatal("expected an error for a nil build function")
	}
}

func TestNewTransportCacheDefaultsCapacity(t *testing.T) {
	for _, capacity := range []int{0, -1} {
		cache := NewTransportCache[cacheKey](capacity)
		if cache.capacity != DefaultTransportCacheCapacity {
			t.Fatalf("NewTransportCache(%d).capacity = %d, want %d", capacity, cache.capacity, DefaultTransportCacheCapacity)
		}
	}
}

func TestTransportCacheSlowBuildAllowsLookupAndPurge(t *testing.T) {
	cache := NewTransportCache[string](2)
	hot := &http.Transport{}
	if _, err := cache.Get("hot", func() (*http.Transport, error) { return hot, nil }); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	resume := func() { unblock.Do(func() { close(release) }) }
	t.Cleanup(func() { resume(); <-done })
	go func() {
		defer close(done)
		_, _ = cache.Get("slow", func() (*http.Transport, error) { close(started); <-release; return &http.Transport{}, nil })
	}()
	<-started
	result := make(chan error, 1)
	go func() {
		tpt, err := cache.Get("hot", func() (*http.Transport, error) { return nil, errors.New("rebuilt a hot key") })
		if err == nil && tpt != hot {
			err = errors.New("unexpected transport for hot key")
		}
		cache.Purge()
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated lookup and purge blocked behind a transport builder")
	}
	resume()
	<-done
	if n := cache.Len(); n != 0 {
		t.Fatalf("pre-purge build repopulated the cache: %d entries", n)
	}
}

func TestTransportCacheGetDoubleCheckReturnsWinnerAndClosesDuplicate(t *testing.T) {
	cache := NewTransportCache[cacheKey](4)
	key := cacheKey{"auth-race", ""}

	idleCh := make(chan struct{})
	closedCh := make(chan struct{})
	var idleOnce sync.Once
	var closedOnce sync.Once

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateIdle:
			idleOnce.Do(func() { close(idleCh) })
		case http.StateClosed:
			closedOnce.Do(func() { close(closedCh) })
		}
	}
	srv.Start()
	defer srv.Close()

	buildEntered := make(chan struct{})
	releaseBuild := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBuild) }) }

	dupTransport := &http.Transport{}
	defer dupTransport.CloseIdleConnections()

	slowDone := make(chan struct{})
	var slowGot *http.Transport
	var errSlow error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(slowDone)
		slowGot, errSlow = cache.Get(key, func() (*http.Transport, error) {
			client := &http.Client{Transport: dupTransport}
			resp, errReq := client.Get(srv.URL)
			if errReq != nil {
				return nil, errReq
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			if errClose := resp.Body.Close(); errClose != nil {
				return nil, errClose
			}
			<-idleCh
			close(buildEntered)
			<-releaseBuild
			return dupTransport, nil
		})
	}()
	defer func() {
		release()
		wg.Wait()
	}()

	select {
	case <-buildEntered:
	case <-slowDone:
		t.Fatalf("slow Get() exited before entering build barrier: (%p, %v)", slowGot, errSlow)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow build to establish idle connection")
	}

	winnerTransport := &http.Transport{}
	fasterDone := make(chan struct{})
	var fastGot *http.Transport
	var errFast error
	wg.Add(1)
	go func() {
		defer wg.Done()
		fastGot, errFast = cache.Get(key, func() (*http.Transport, error) {
			return winnerTransport, nil
		})
		close(fasterDone)
	}()

	select {
	case <-fasterDone:
	case <-time.After(1 * time.Second):
		t.Fatal("second Get() for same key blocked while first build() was running")
	}
	if errFast != nil || fastGot != winnerTransport {
		t.Fatalf("fast Get() = (%p, %v), want (%p, nil)", fastGot, errFast, winnerTransport)
	}

	release()
	wg.Wait()

	if errSlow != nil || slowGot != winnerTransport {
		t.Fatalf("slow Get() = (%p, %v), want winner (%p, nil)", slowGot, errSlow, winnerTransport)
	}
	if gotLen := cache.Len(); gotLen != 1 {
		t.Fatalf("cache.Len() = %d, want 1", gotLen)
	}

	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected duplicate transport idle connection to be closed on double-check hit")
	}
}
