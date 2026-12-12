package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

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

	return &OutboundTransformer{
		Outbound: inner,
		config:   config,
		baseURL:  baseURL,
		tokens:   newTokenManager(identityURL, credType, nil),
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
	switch {
	case host == "gateway.qoder.com.cn", strings.HasSuffix(host, ".qoder.com.cn"), strings.HasSuffix(host, ".qoder.cn"):
		parsed.Host = "openapi.qoder.com.cn"
	case host == "api3.qoder.sh", host == "api.qoder.sh", strings.HasSuffix(host, ".qoder.sh"):
		parsed.Host = "openapi.qoder.sh"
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

	body, err := buildRequestBody(oaiReq)
	if err != nil {
		return nil, err
	}

	key := t.config.APIKeyProvider.Get(ctx)

	credential, err := t.tokens.resolve(ctx, key)
	if err != nil {
		return nil, err
	}

	requestURL := t.baseURL + chatPath

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Accept-Encoding", "identity")
	headers.Set("X-Model-Key", llmReq.Model)
	headers.Set("X-Model-Source", "system")

	if credential.pat != nil {
		cosyHeaders, signErr := buildCosyHeaders(body, requestURL, credential.pat)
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
		},
		Headers:   headers,
		Body:      body,
		APIFormat: string(llm.APIFormatOpenAIChatCompletion),
		// The Qoder protocol headers (COSY signature, model key, Accept) are part of
		// the signed request, so an inbound request must not be able to overwrite them.
		SkipInboundQueryMerge:  true,
		SkipInboundHeaderMerge: true,
		// The gateway answers this route with an event stream even for a
		// non-streaming call, and rejects `Accept: application/json` with HTTP 500.
		PreserveAcceptHeader: true,
	}, nil
}

// TransformError drops the cached credential when the upstream rejected it, so the
// next attempt exchanges a fresh one instead of reusing a revoked token.
func (t *OutboundTransformer) TransformError(ctx context.Context, err *httpclient.Error) *llm.ResponseError {
	if err != nil && isAuthStatus(err.StatusCode, err.Body) {
		t.tokens.invalidateAll()
	}

	return t.Outbound.TransformError(ctx, err)
}

// TransformResponse turns a complete SSE body into a unified response.
func (t *OutboundTransformer) TransformResponse(ctx context.Context, httpResp *httpclient.Response) (*llm.Response, error) {
	if httpResp == nil {
		return nil, fmt.Errorf("qoder: http response is nil")
	}

	if httpResp.StatusCode >= 400 {
		if isAuthStatus(httpResp.StatusCode, httpResp.Body) {
			t.tokens.invalidateAll()
		}

		return nil, fmt.Errorf("qoder: HTTP error %d: %s", httpResp.StatusCode, truncateForError(httpResp.Body))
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

		return nil, err
	}

	aggregated, _, err := openai.AggregateStreamChunks(ctx, unwrapped, openai.DefaultTransformChunk)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to aggregate response: %w", err)
	}

	var oaiResp openai.Response
	if err := json.Unmarshal(aggregated, &oaiResp); err != nil {
		return nil, fmt.Errorf("qoder: failed to decode aggregated response: %w", err)
	}

	return oaiResp.ToLLMResponse(), nil
}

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

			return nil, err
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

	return t.Outbound.TransformStream(ctx, filtered)
}

// AggregateStreamChunks unwraps the envelope before delegating to the OpenAI aggregator.
func (t *OutboundTransformer) AggregateStreamChunks(
	ctx context.Context,
	chunks []*httpclient.StreamEvent,
) ([]byte, llm.ResponseMeta, error) {
	unwrapped, err := unwrapEvents(chunks)
	if err != nil {
		return nil, llm.ResponseMeta{}, err
	}

	return openai.AggregateStreamChunks(ctx, unwrapped, openai.DefaultTransformChunk)
}

// invalidateOnAuthFailure drops the cached credential when an envelope reported an
// authentication failure, so the next attempt exchanges a fresh one.
func (t *OutboundTransformer) invalidateOnAuthFailure(err error) {
	var upstream *upstreamError
	if errors.As(err, &upstream) && upstream.isAuthFailure() {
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
