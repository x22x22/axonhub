package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/server/biz"
)

func TestQoderExchangeGuard_NegativeCache(t *testing.T) {
	g := newQoderExchangeGuard()
	key := hashKey("sa-not-a-real-key")

	require.False(t, g.isRejected(key), "an unknown key must reach the lookup")

	g.reject(key)
	require.True(t, g.isRejected(key), "a rejected key must be refused without a lookup")

	// A different key is unaffected, so a retry storm on one key does not block others.
	require.False(t, g.isRejected(hashKey("sa-other-key")))
}

func TestQoderExchangeGuard_NegativeCacheExpires(t *testing.T) {
	g := newQoderExchangeGuard()
	key := hashKey("sa-expired")

	g.mu.Lock()
	g.rejected[key] = time.Now().Add(-time.Second)
	g.mu.Unlock()

	require.False(t, g.isRejected(key), "an expired entry must not keep refusing the key")
}

func TestQoderExchangeGuard_NegativeCacheIsBounded(t *testing.T) {
	g := newQoderExchangeGuard()

	for i := range qoderRejectMaxEntries + 100 {
		g.reject(hashKey(strings.Repeat("x", i%32) + string(rune(i))))
	}

	g.mu.Lock()
	size := len(g.rejected)
	g.mu.Unlock()

	require.LessOrEqual(t, size, qoderRejectMaxEntries,
		"the negative cache must stay bounded under key enumeration")
}

func TestQoderExchangeGuard_HashDoesNotRevealKey(t *testing.T) {
	raw := "sa-super-secret-value"
	h := hashKey(raw)

	require.NotContains(t, h, raw)
	require.Len(t, h, 64, "the cache key is a sha256 hex digest")
}

func TestQoderExchangeGuard_IPRateLimit(t *testing.T) {
	g := newQoderExchangeGuard()
	const ip = "203.0.113.7"

	// A healthy address is never throttled, however many times it is checked.
	for range qoderIPFailureLimit + 5 {
		require.True(t, g.allowIP(ip))
	}

	for range qoderIPFailureLimit {
		g.recordIPFailure(ip)
	}

	require.False(t, g.allowIP(ip), "the limit must trip after the configured failures")

	// Another address is unaffected.
	require.True(t, g.allowIP("203.0.113.8"))
}

func TestQoderExchangeGuard_IPWindowRollsOver(t *testing.T) {
	g := newQoderExchangeGuard()
	const ip = "203.0.113.9"

	g.mu.Lock()
	g.ipWindows[ip] = &qoderIPWindow{
		start:    time.Now().Add(-2 * qoderIPFailureWindow),
		failures: qoderIPFailureLimit,
	}
	g.mu.Unlock()

	require.True(t, g.allowIP(ip), "a stale window must not keep throttling the address")
}

// TestQoderProxy_RejectsOversizedDeclaredBody proves the size check runs before any
// upstream work: the handler has no upstream credential configured, so reaching the
// token exchange would answer 502 instead of 413.
func TestQoderProxy_RejectsOversizedDeclaredBody(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := NewQoderGatewayHandlers(nil, nil, nil)
	upstream, err := url.Parse("https://gateway.example.invalid")
	require.NoError(t, err)

	router := gin.New()
	router.POST(QoderChatPath, func(c *gin.Context) {
		h.proxy(c, &biz.QoderGatewaySettings{}, upstream, qoderIdentity{APIKeyID: 1, ProjectID: 1})
	})

	req := httptest.NewRequest(http.MethodPost, QoderChatPath, strings.NewReader("x"))
	req.ContentLength = qoderGatewayMaxBodyBytes + 1
	req.Header.Set("Content-Length", "1")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "body: %s", w.Body.String())
	require.Contains(t, w.Body.String(), "PAYLOAD_TOO_LARGE")
}

// TestQoderProxy_StreamsBodyWithoutBuffering verifies the declared length is carried
// to the upstream and the payload arrives intact, which is what the streaming path
// must preserve compared with the previous buffered implementation.
func TestQoderProxy_StreamsBodyWithoutBuffering(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var (
		gotLength int64
		gotBody   string
	)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLength = r.ContentLength

		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		gotBody = string(raw)

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstreamSrv.Close()

	h := NewQoderGatewayHandlers(nil, nil, nil)
	h.tokenCache = "upstream-token"
	h.tokenKey = "sa-official|" + upstreamSrv.URL
	h.tokenExp = time.Now().Add(time.Hour)

	upstream, err := url.Parse(upstreamSrv.URL)
	require.NoError(t, err)

	router := gin.New()
	router.POST(QoderModelListPath, func(c *gin.Context) {
		h.proxy(c, &biz.QoderGatewaySettings{UpstreamKey: "sa-official"},
			upstream, qoderIdentity{APIKeyID: 1, ProjectID: 1})
	})

	payload := strings.Repeat("a", 8192)
	req := httptest.NewRequest(http.MethodPost, QoderModelListPath, strings.NewReader(payload))
	req.ContentLength = int64(len(payload))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.Equal(t, int64(len(payload)), gotLength, "the declared length must reach the upstream")
	require.Equal(t, payload, gotBody, "the payload must arrive intact")
}

func TestQoderUsageQueue_DrainsOnClose(t *testing.T) {
	q := newQoderUsageQueue()

	var (
		mu      sync.Mutex
		written []biz.QoderGatewayUsage
	)

	q.start(func(_ context.Context, record biz.QoderGatewayUsage) error {
		mu.Lock()
		defer mu.Unlock()
		written = append(written, record)

		return nil
	})

	const total = 200
	for i := range total {
		q.enqueue(qoderUsageTask{
			ctx:    context.Background(),
			record: biz.QoderGatewayUsage{APIKeyID: i + 1, ProjectID: 1},
		})
	}

	q.close(context.Background())

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, written, total, "every queued record must be written before close returns")
	require.Zero(t, q.droppedRecords.Load())
}

func TestQoderUsageQueue_DropsWhenFull(t *testing.T) {
	q := newQoderUsageQueue()
	q.enqueueTimeout = 20 * time.Millisecond

	release := make(chan struct{})
	started := make(chan struct{}, qoderUsageWorkers)

	q.start(func(_ context.Context, _ biz.QoderGatewayUsage) error {
		select {
		case started <- struct{}{}:
		default:
		}

		<-release

		return nil
	})

	// Keep every worker busy so the buffer cannot drain.
	first := qoderUsageTask{ctx: context.Background(), record: biz.QoderGatewayUsage{APIKeyID: 1}}
	q.enqueue(first)

	for range qoderUsageWorkers - 1 {
		q.enqueue(qoderUsageTask{
			ctx:    context.Background(),
			record: biz.QoderGatewayUsage{APIKeyID: 1},
		})
	}

	for range qoderUsageWorkers {
		<-started
	}

	// Fill the buffer, then overflow it.
	for i := range qoderUsageQueueSize {
		q.enqueue(qoderUsageTask{
			ctx:    context.Background(),
			record: biz.QoderGatewayUsage{APIKeyID: i + 2},
		})
	}

	require.Zero(t, q.droppedRecords.Load(), "the buffer must absorb its own capacity")

	for i := range 5 {
		q.enqueue(qoderUsageTask{
			ctx:    context.Background(),
			record: biz.QoderGatewayUsage{APIKeyID: i + 1000},
		})
	}

	require.Equal(t, int64(5), q.droppedRecords.Load(),
		"a full queue must drop records instead of spawning unbounded goroutines")

	close(release)
	q.close(context.Background())
}

func TestQoderUsageQueue_RecoversFromWriterPanic(t *testing.T) {
	q := newQoderUsageQueue()

	var (
		mu    sync.Mutex
		calls int
	)

	q.start(func(_ context.Context, _ biz.QoderGatewayUsage) error {
		mu.Lock()
		calls++
		current := calls
		mu.Unlock()

		if current == 1 {
			panic("writer exploded")
		}

		return nil
	})

	for i := range 3 {
		q.enqueue(qoderUsageTask{
			ctx:    context.Background(),
			record: biz.QoderGatewayUsage{APIKeyID: i + 1},
		})
	}

	q.close(context.Background())

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 3, calls, "a panicking write must not kill the worker")
}

func TestQoderUsageQueue_ReportsWriterError(t *testing.T) {
	q := newQoderUsageQueue()

	q.start(func(_ context.Context, _ biz.QoderGatewayUsage) error {
		return errors.New("database is down")
	})

	q.enqueue(qoderUsageTask{
		ctx:    context.Background(),
		record: biz.QoderGatewayUsage{APIKeyID: 1},
	})

	// close must still return; a failing writer must not block the drain.
	done := make(chan struct{})

	go func() {
		q.close(context.Background())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close must not hang on a failing writer")
	}
}

func TestQoderUsageQueue_RefusesAfterClose(t *testing.T) {
	q := newQoderUsageQueue()
	q.start(func(context.Context, biz.QoderGatewayUsage) error { return nil })
	q.close(context.Background())

	q.enqueue(qoderUsageTask{
		ctx:    context.Background(),
		record: biz.QoderGatewayUsage{APIKeyID: 1},
	})

	require.Equal(t, int64(1), q.droppedRecords.Load())
}
