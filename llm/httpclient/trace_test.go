package httpclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// newRecordingProvider 安装把 span 收进内存的全局 TracerProvider，测试结束复原，
// 避免污染其它用例（otel.SetTracerProvider 是进程级全局状态）。
func newRecordingProvider(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = provider.Shutdown(context.Background())
	})

	return recorder
}

// findAttr 在 span 属性里按 key 取值。
func findAttr(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.Emit(), true
		}
	}
	return "", false
}

// clientSpans 过滤出客户端类型的 span。
func clientSpans(spans []sdktrace.ReadOnlySpan) []sdktrace.ReadOnlySpan {
	out := make([]sdktrace.ReadOnlySpan, 0, len(spans))
	for _, span := range spans {
		if span.SpanKind() == oteltrace.SpanKindClient {
			out = append(out, span)
		}
	}
	return out
}

// 核心验收点：上游调用必须产生 client span，并带上 server.address / server.port。
// 这样“opencode → axonhub → 上游”里能区分网关自己慢还是上游慢。
func TestDoEmitsUpstreamClientSpan(t *testing.T) {
	recorder := newRecordingProvider(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	client := NewHttpClient()
	_, err := client.Do(context.Background(), &Request{
		Method:  http.MethodPost,
		URL:     srv.URL + "/v1/chat/completions",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{"model":"test"}`),
	})
	require.NoError(t, err)

	spans := clientSpans(recorder.Ended())
	require.Len(t, spans, 1, "一次上游调用应产生恰好一条 client span")

	span := spans[0]
	attrs := span.Attributes()

	serverAddr, ok := findAttr(attrs, "server.address")
	require.True(t, ok, "client span 必须带 server.address，实际属性=%v", attrs)
	require.Equal(t, "127.0.0.1", serverAddr)

	serverPort, ok := findAttr(attrs, "server.port")
	require.True(t, ok, "client span 必须带 server.port")
	require.NotEmpty(t, serverPort)

	method, ok := findAttr(attrs, "http.request.method")
	require.True(t, ok)
	require.Equal(t, http.MethodPost, method)

	urlFull, ok := findAttr(attrs, "url.full")
	require.True(t, ok)
	require.Contains(t, urlFull, "/v1/chat/completions")

	status, ok := findAttr(attrs, "http.response.status_code")
	require.True(t, ok)
	require.Equal(t, "200", status)
}

// 流式路径也必须产生 span（网关绝大多数流量走 DoStream）。
func TestDoStreamEmitsUpstreamClientSpan(t *testing.T) {
	recorder := newRecordingProvider(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"delta\":\"hi\"}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewHttpClient()
	stream, err := client.DoStream(context.Background(), &Request{
		Method:  http.MethodPost,
		URL:     srv.URL + "/v1/chat/completions",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{"model":"test","stream":true}`),
	})
	require.NoError(t, err)
	if stream != nil {
		_ = stream.Close()
	}

	spans := clientSpans(recorder.Ended())
	require.NotEmpty(t, spans, "流式上游调用也应产生 client span")

	_, ok := findAttr(spans[0].Attributes(), "server.address")
	require.True(t, ok, "流式 client span 必须带 server.address")
}

// 上游返回 4xx/5xx 时，span 状态必须标成 Error —— 否则在 ClickStack 里
// “错误率”会失真，排障时看不到上游失败。
func TestUpstreamClientSpanMarksErrorStatus(t *testing.T) {
	recorder := newRecordingProvider(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	defer srv.Close()

	client := NewHttpClient()
	_, err := client.Do(context.Background(), &Request{
		Method:  http.MethodPost,
		URL:     srv.URL,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{}`),
	})
	require.Error(t, err, "429 应返回错误")

	spans := clientSpans(recorder.Ended())
	require.NotEmpty(t, spans)

	span := spans[0]
	require.Equal(t, sdktrace.Status{Code: 1, Description: "429 Too Many Requests"}, span.Status(),
		"上游非 2xx 时必须把 span 状态置为 Error")
}

// 未配置 OTLP endpoint 时（默认 no-op provider），不得改变原有行为，也不得 panic。
func TestUpstreamSpanNoopProviderKeepsBehavior(t *testing.T) {
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	client := NewHttpClient()
	resp, err := client.Do(context.Background(), &Request{
		Method:  http.MethodPost,
		URL:     srv.URL,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{}`),
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
}

// Transport 的契约不能因为埋点而改变：调用方仍依赖 *http.Transport 取连接池配置。
func TestTransportTypeUnchanged(t *testing.T) {
	hc := NewHttpClient()
	tr, ok := hc.GetNativeClient().Transport.(*http.Transport)
	require.True(t, ok, "埋点不得改变 Transport 的动态类型")
	require.Equal(t, 100, tr.MaxIdleConnsPerHost)
}
