package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

// Config holds the configuration for the Qoder outbound transformer.
type Config struct {
	// BaseURL is the Qoder gateway origin, e.g. https://gateway.qoder.com.cn.
	BaseURL string `json:"base_url,omitempty"`

	// IdentityURL is the Qoder identity origin used for credential exchange.
	// When empty it is derived from BaseURL.
	IdentityURL string `json:"identity_url,omitempty"`

	// CredentialType selects the identity flow for the configured keys.
	CredentialType CredentialType `json:"credential_type,omitempty"`

	// APIKeyProvider provides the configured service account keys or personal access tokens.
	APIKeyProvider auth.APIKeyProvider `json:"-"`

	// HTTPClient performs the identity and inference calls. When nil the shared
	// default client is used; a channel passes its own so the configured proxy and
	// TLS settings apply to the token exchange too.
	HTTPClient *httpclient.HttpClient `json:"-"`

	// tokenManager overrides the process-wide credential cache. Tests use it for
	// isolation; production relies on the shared one so a channel rebuild does not
	// discard credentials the in-flight requests are still using.
	tokenManager *tokenManager
}

// OutboundTransformer talks to the Qoder agent_chat_generation SSE route.
//
// Qoder wraps every model chunk in an outer envelope and authenticates either
// with a service account bearer token or with a per-request COSY signature, so
// the OpenAI transformer is embedded for the inner payload handling only.
type OutboundTransformer struct {
	transformer.Outbound

	config  *Config
	baseURL string
	tokens  *tokenManager
	tasks   *taskRegistry
}

// NewOutboundTransformer creates a Qoder outbound transformer with legacy parameters.
func NewOutboundTransformer(baseURL, apiKey string) (transformer.Outbound, error) {
	return NewOutboundTransformerWithConfig(&Config{
		BaseURL:        baseURL,
		CredentialType: CredentialAuto,
		APIKeyProvider: auth.NewStaticKeyProvider(apiKey),
	})
}

// NewOutboundTransformerWithConfig creates a Qoder outbound transformer with unified configuration.
func NewOutboundTransformerWithConfig(config *Config) (transformer.Outbound, error) {
	if config == nil {
		return nil, fmt.Errorf("qoder: config cannot be nil")
	}

	if config.APIKeyProvider == nil {
		return nil, fmt.Errorf("qoder: API key provider is required")
	}

	baseURL := strings.TrimSuffix(strings.TrimSpace(config.BaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("qoder: base URL is required")
	}

	identityURL := strings.TrimSuffix(strings.TrimSpace(config.IdentityURL), "/")
	if identityURL == "" {
		identityURL = DeriveIdentityURL(baseURL)
	}

	credType := config.CredentialType
	if credType == "" {
		credType = CredentialAuto
	}

	inner, err := openai.NewOutboundTransformerWithConfig(&openai.Config{
		PlatformType:   openai.PlatformOpenAI,
		BaseURL:        baseURL,
		APIKeyProvider: config.APIKeyProvider,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid Qoder transformer configuration: %w", err)
	}

	manager := config.tokenManager
	if manager == nil {
		manager = sharedTokenManager(identityURL, credType, config.HTTPClient)
	}

	return &OutboundTransformer{
		Outbound: inner,
		config:   config,
		baseURL:  baseURL,
		tokens:   manager,
		tasks:    newTaskRegistry(),
	}, nil
}

// DeriveIdentityURL maps a Qoder gateway origin to its identity origin.
//
// Only the China region mapping (gateway.qoder.com.cn -> openapi.qoder.com.cn) is
// verified against the live service. The .qoder.sh branch follows the reference
// client's endpoint table and has NOT been exercised; a channel pointed at the
// international region should set IdentityURL explicitly if this mapping is wrong.
func DeriveIdentityURL(baseURL string) string {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}

	host := parsed.Hostname()

	var identityHost string

	switch {
	case host == "gateway.qoder.com.cn", strings.HasSuffix(host, ".qoder.com.cn"), strings.HasSuffix(host, ".qoder.cn"):
		identityHost = "openapi.qoder.com.cn"
	case host == "api3.qoder.sh", host == "api.qoder.sh", strings.HasSuffix(host, ".qoder.sh"):
		identityHost = "openapi.qoder.sh"
	}

	if identityHost != "" {
		// An explicit port usually means a reverse proxy in front of the gateway,
		// and the identity service is then reachable on the same port.
		if port := parsed.Port(); port != "" {
			identityHost = net.JoinHostPort(identityHost, port)
		}

		parsed.Host = identityHost
	}

	parsed.Path = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""

	return strings.TrimSuffix(parsed.String(), "/")
}

// APIFormat reports the wire format of the inner payload, which is OpenAI chat completions.
func (t *OutboundTransformer) APIFormat() llm.APIFormat {
	return llm.APIFormatOpenAIChatCompletion
}

// TransformRequest builds the Qoder agent request and resolves the credentials for it.
func (t *OutboundTransformer) TransformRequest(ctx context.Context, llmReq *llm.Request) (*httpclient.Request, error) {
	if llmReq == nil {
		return nil, fmt.Errorf("qoder: chat completion request is nil")
	}

	if llmReq.Model == "" {
		return nil, fmt.Errorf("qoder: model is required")
	}

	if len(llmReq.Messages) == 0 {
		return nil, fmt.Errorf("%w: messages are required", transformer.ErrInvalidRequest)
	}

	oaiReq := openai.RequestFromLLM(llmReq)

	key := t.config.APIKeyProvider.Get(ctx)
	credentialID := credentialID(key)

	credential, err := t.tokens.resolve(ctx, key)
	if err != nil {
		return nil, err
	}

	// The catalog is best effort: a request must still go out when discovery fails.
	models := t.tokens.models(ctx, key, t.baseURL)

	var (
		model    *CatalogModel
		modelKey = llmReq.Model
		resolved = false
	)

	if models != nil {
		found, ok := resolveCatalogModel(models, llmReq.Model)
		if !ok {
			// The upstream answers an unknown model code with the default pool
			// instead of an error, so a typo would silently bill another model.
			return nil, fmt.Errorf("qoder: model %q is not in the gateway catalog", llmReq.Model)
		}

		model = &found
		modelKey = found.ID
		resolved = true
	}

	task := t.tasks.resolve(credentialID, modelKey, openingUserText(oaiReq))

	body, err := buildRequestBody(oaiReq, model, task)
	if err != nil {
		return nil, err
	}

	_ = resolved

	// The gateway's Encode=1 route expects the whole body in Qoder's custom Base64,
	// and the COSY signature covers the encoded bytes.
	encodedBody := qoderEncode(body)

	requestURL := t.baseURL + chatPath

	modelSource := "system"
	if model != nil && model.Source != "" {
		modelSource = model.Source
	}

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Accept-Encoding", "identity")
	headers.Set("X-Model-Key", modelKey)
	headers.Set("X-Model-Source", modelSource)

	if credential.pat != nil {
		cosyHeaders, signErr := buildCosyHeaders(encodedBody, requestURL, credential.pat, true)
		if signErr != nil {
			return nil, signErr
		}

		for name, values := range cosyHeaders {
			for _, value := range values {
				headers.Add(name, value)
			}
		}
	} else {
		headers.Set("Authorization", "Bearer "+credential.accessToken)
	}

	return &httpclient.Request{
		Method: http.MethodPost,
		URL:    requestURL,
		Query: url.Values{
			"FetchKeys": []string{chatFetchKeys},
			"AgentId":   []string{chatAgentID},
			"Encode":    []string{"1"},
		},
		Headers: headers,
		Body:    encodedBody,
		// Only the credential digest travels with the request, so a logged request
		// can never leak the configured key.
		Metadata:  map[string]string{credentialMetadataKey: credentialID},
		APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		// The Qoder protocol headers (COSY signature, model key, Accept) are part of
		// the signed request, so an inbound request must not be able to overwrite them.
		SkipInboundQueryMerge:  true,
		SkipInboundHeaderMerge: true,
		// The gateway answers this route with an event stream even for a
		// non-streaming call, and rejects `Accept: application/json` with HTTP 500.
		PreserveAcceptHeader: true,
		// The stream must not be buffered by a transparent gzip round trip.
		PreserveAcceptEncoding: true,
	}, nil
}

// credentialMetadataKey names the request metadata entry that carries the
// credential digest, so a failure can evict exactly the credential that produced it.
const credentialMetadataKey = "qoder.credential_id"

// credentialIDOf recovers the credential digest a request was signed with.
func credentialIDOf(req *httpclient.Request) string {
	if req == nil || req.Metadata == nil {
		return ""
	}

	return req.Metadata[credentialMetadataKey]
}

// TransformError drops the cached credential when the upstream rejected it, so the
// next attempt exchanges a fresh one instead of reusing a revoked token, and maps
// the status onto one axonhub can act on: a queued model is a throttle worth
// retrying, and a provider failure is a server-side stumble.
func (t *OutboundTransformer) TransformError(ctx context.Context, err *httpclient.Error) *llm.ResponseError {
	if err == nil {
		return t.Outbound.TransformError(ctx, err)
	}

	upstream := &upstreamError{status: err.StatusCode, body: string(err.Body)}
	if upstream.isAuthFailure() {
		t.evictCredential(credentialIDOf(err.Request))
	}

	respErr := t.Outbound.TransformError(ctx, err)
	if respErr == nil {
		return respErr
	}

	respErr.StatusCode = upstream.mappedStatus()

	// The wait the upstream asked for travels in the message: the pipeline classifies
	// a retry on the status alone, and a ResponseError does not carry the headers a
	// Retry-After would live in.
	if seconds := upstream.retryAfterSeconds(); seconds > 0 {
		respErr.Detail.Message = fmt.Sprintf("%s (upstream asked to retry after %ds)",
			respErr.Detail.Message, seconds)
	}

	return respErr
}

// upstreamResponseError renders an in-stream upstream rejection as an axonhub error.
//
// Returning a typed error (rather than a bare one) is what lets the pipeline retry
// a queued request or a provider failure instead of failing the call outright.
func upstreamResponseError(err error) error {
	var upstream *upstreamError
	if !errors.As(err, &upstream) {
		return err
	}

	return &llm.ResponseError{
		StatusCode: upstream.mappedStatus(),
		Detail: llm.ErrorDetail{
			Message: upstream.Error(),
			Type:    "qoder_upstream_error",
			Code:    codeFromBody(upstream.body),
		},
	}
}

// TransformResponse turns a complete SSE body into a unified response.
func (t *OutboundTransformer) TransformResponse(ctx context.Context, httpResp *httpclient.Response) (*llm.Response, error) {
	if httpResp == nil {
		return nil, fmt.Errorf("qoder: http response is nil")
	}

	if httpResp.StatusCode >= 400 {
		upstream := &upstreamError{status: httpResp.StatusCode, body: string(httpResp.Body)}
		if upstream.isAuthFailure() {
			t.evictCredential(credentialIDOf(httpResp.Request))
		}

		return nil, upstreamResponseError(upstream)
	}

	if len(httpResp.Body) == 0 {
		return nil, fmt.Errorf("qoder: response body is empty")
	}

	events, err := parseSSEBody(httpResp.Body)
	if err != nil {
		return nil, err
	}

	unwrapped, err := unwrapEvents(events)
	if err != nil {
		t.invalidateOnAuthFailure(err)

		return nil, upstreamResponseError(err)
	}

	// Every frame was noise or a quota marker: handing back an empty success would
	// hide the real answer from the caller.
	if len(unwrapped) == 0 {
		return nil, truncatedStreamError("the stream carried no model chunks")
	}

	aggregated, _, err := openai.AggregateStreamChunks(ctx, applyThinkingToEvents(unwrapped), openai.DefaultTransformChunk)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to aggregate response: %w", err)
	}

	var oaiResp openai.Response
	if err := json.Unmarshal(aggregated, &oaiResp); err != nil {
		return nil, fmt.Errorf("qoder: failed to decode aggregated response: %w", err)
	}

	// A stream that ended without the terminator and without a finish reason was
	// cut short; reporting it as a success would return a partial answer. The
	// aggregator fills a missing finish reason with "stop", so the raw chunks are
	// the only place the difference is still visible.
	if !hasDoneMarker(events) && !hasFinishReasonInChunks(unwrapped) {
		return nil, truncatedStreamError("the stream ended without a terminator")
	}

	return oaiResp.ToLLMResponse(), nil
}

// hasFinishReasonInChunks reports whether any chunk announced a finish reason.
func hasFinishReasonInChunks(events []*httpclient.StreamEvent) bool {
	for _, event := range events {
		if event == nil {
			continue
		}

		if reason := gjson.GetBytes(event.Data, "choices.0.finish_reason"); reason.Exists() && reason.String() != "" {
			return true
		}
	}

	return false
}

// truncatedStreamError reports an incomplete stream as a transport failure, which
// the pipeline treats as retryable.
func truncatedStreamError(detail string) error {
	return &llm.ResponseError{
		StatusCode: http.StatusBadGateway,
		Detail: llm.ErrorDetail{
			Message: "qoder connection ended prematurely: " + detail,
			Type:    "qoder_truncated_stream",
		},
	}
}

// doneTrackingStream fails a stream that ended without the terminator.
type doneTrackingStream struct {
	inner     streams.Stream[*llm.Response]
	sawDone   bool
	sawFinish bool
	err       error
}

func (s *doneTrackingStream) Next() bool {
	if !s.inner.Next() {
		if !s.sawDone && !s.sawFinish && s.err == nil && s.inner.Err() == nil {
			s.err = truncatedStreamError("the stream ended without a terminator")
		}

		return false
	}

	current := s.inner.Current()
	if current == llm.DoneResponse {
		s.sawDone = true

		return true
	}

	for _, choice := range current.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.sawFinish = true
		}
	}

	return true
}

func (s *doneTrackingStream) Current() *llm.Response { return s.inner.Current() }

func (s *doneTrackingStream) Err() error {
	if s.err != nil {
		return s.err
	}

	return s.inner.Err()
}

func (s *doneTrackingStream) Close() error { return s.inner.Close() }

// TransformStream unwraps the Qoder envelope and delegates the inner chunks to OpenAI.
func (t *OutboundTransformer) TransformStream(
	ctx context.Context,
	stream streams.Stream[*httpclient.StreamEvent],
) (streams.Stream[*llm.Response], error) {
	unwrapped := streams.MapErr(stream, func(event *httpclient.StreamEvent) (*httpclient.StreamEvent, error) {
		if event == nil {
			return nil, nil
		}

		inner, err := unwrapEnvelope(event.Data)
		if err != nil {
			t.invalidateOnAuthFailure(err)

			return nil, upstreamResponseError(err)
		}

		if len(inner) == 0 {
			return nil, nil
		}

		return &httpclient.StreamEvent{
			LastEventID: event.LastEventID,
			Type:        event.Type,
			Data:        inner,
		}, nil
	})

	filtered := streams.Filter(unwrapped, func(event *httpclient.StreamEvent) bool {
		return event != nil
	})

	transformed, err := t.Outbound.TransformStream(ctx, &thinkingStream{inner: filtered})
	if err != nil {
		return nil, err
	}

	return &doneTrackingStream{inner: transformed}, nil
}

// thinkingStream splits inline reasoning tags as a stream flows through, and emits
// whatever the parser still holds once the source is exhausted.
type thinkingStream struct {
	inner     streams.Stream[*httpclient.StreamEvent]
	parser    *thinkingParser
	current   *httpclient.StreamEvent
	lastChunk []byte
	flushed   bool
}

func (s *thinkingStream) Next() bool {
	if s.parser == nil {
		s.parser = newThinkingParser()
	}

	if s.inner.Next() {
		event := s.inner.Current()
		if event == nil {
			s.current = nil

			return true
		}

		rewritten := applyThinking(event.Data, s.parser)

		s.current = &httpclient.StreamEvent{
			LastEventID: event.LastEventID,
			Type:        event.Type,
			Data:        rewritten,
		}

		if len(rewritten) > 0 && rewritten[0] == '{' {
			s.lastChunk = rewritten
		}

		return true
	}

	if s.flushed {
		return false
	}

	s.flushed = true

	if tail := flushThinking(s.parser, s.lastChunk); tail != nil {
		s.current = &httpclient.StreamEvent{Data: tail}

		return true
	}

	return false
}

func (s *thinkingStream) Current() *httpclient.StreamEvent { return s.current }

func (s *thinkingStream) Err() error { return s.inner.Err() }

func (s *thinkingStream) Close() error { return s.inner.Close() }

// AggregateStreamChunks unwraps the envelope before delegating to the OpenAI aggregator.
func (t *OutboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	unwrapped, err := unwrapEvents(chunks)
	if err != nil {
		return nil, llm.ResponseMeta{}, upstreamResponseError(err)
	}

	return openai.AggregateStreamChunks(ctx, applyThinkingToEvents(unwrapped), openai.DefaultTransformChunk)
}

// evictCredential drops one cached credential, or every one when the failing
// credential cannot be identified (an error raised mid-stream).
func (t *OutboundTransformer) evictCredential(id string) {
	if id == "" {
		t.tokens.invalidateAll()

		return
	}

	t.tokens.invalidate(id)
}

// invalidateOnAuthFailure drops the cached credential when an envelope reported an
// authentication failure, so the next attempt exchanges a fresh one.
func (t *OutboundTransformer) invalidateOnAuthFailure(err error) {
	var upstream *upstreamError
	if errors.As(err, &upstream) && upstream.isAuthFailure() {
		// A mid-stream failure carries no request, so the credential cannot be
		// narrowed down here.
		t.tokens.invalidateAll()
	}
}

// unwrapEvents applies the envelope decoding to a slice of frames, dropping empty ones.
func unwrapEvents(events []*httpclient.StreamEvent) ([]*httpclient.StreamEvent, error) {
	out := make([]*httpclient.StreamEvent, 0, len(events))

	for _, event := range events {
		if event == nil {
			continue
		}

		inner, err := unwrapEnvelope(event.Data)
		if err != nil {
			return nil, err
		}

		if len(inner) == 0 {
			continue
		}

		out = append(out, &httpclient.StreamEvent{
			LastEventID: event.LastEventID,
			Type:        event.Type,
			Data:        inner,
		})
	}

	return out, nil
}
