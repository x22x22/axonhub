package qoder

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// failureKind classifies an upstream rejection so the channel can decide whether
// to re-exchange the credential and whether the request is worth retrying.
type failureKind int

const (
	// failureOther is a rejection this channel has no specific handling for.
	failureOther failureKind = iota
	// failureAuth means the presented credential is no longer usable.
	failureAuth
	// failureThrottle means the model is queued or rate limited: the credential is
	// fine, but the request is worth retrying later.
	failureThrottle
	// failureTransient means the provider itself stumbled.
	failureTransient
	// failureQuota means the account cannot serve this request until the quota
	// resets: retrying now only burns the same answer again.
	failureQuota
)

// upstreamError is a failure the Qoder gateway reported, either as an HTTP status
// or inside an otherwise successful stream envelope.
type upstreamError struct {
	status int
	body   string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("qoder upstream returned status %d: %s", e.status, truncateForError([]byte(e.body)))
}

// authCodes are the upstream business codes that mean the presented credential is
// no longer usable, so the cached one must be dropped and exchanged again.
var authCodes = map[string]bool{
	"101":    true, // signature invalid
	"105":    true, // auth
	"100401": true, // unauthorized
	"12153":  true, // session token expired
}

// quotaCodes are the upstream business codes that mean the account is out of
// budget for now. Re-exchanging the credential cannot fix them.
var quotaCodes = map[string]bool{
	"110": true, // billing daily count
	"112": true, // quota exhausted
	"114": true, // trial restricted
	"402": true, // hard quota
}

// queueMarkers are the markers Qoder puts in a rejection body when the answer is
// "the model is queued / the service is saturated" rather than "your credential is
// dead". The body arrives JSON-nested inside the envelope's own JSON, so every
// inner quote is escaped; the matcher strips backslashes first.
var queueMarkers = []*regexp.Regexp{
	regexp.MustCompile(`"code"\s*:\s*"?10605"?`),
	regexp.MustCompile(`"isQueued"\s*:\s*true`),
	regexp.MustCompile(`"queueCount"`),
	regexp.MustCompile(`"serviceAvailable"\s*:\s*false`),
	regexp.MustCompile(`"retryAfterSeconds"\s*:\s*\d+`),
}

var retryAfterPattern = regexp.MustCompile(`"retryAfterSeconds"\s*:\s*(\d+)`)

// providerFailureStatus is the status the reference gateway treats as a provider
// failure rather than a bad request. axonhub only retries 429 and 5xx, so it is
// reported as a bad gateway.
const providerFailureStatus = http.StatusTeapot

// kind classifies the failure.
//
// Throttle is checked before auth on purpose: a queue answer travels in a 401/403
// and its text mentions tokens, and reading it as an auth failure would evict a
// healthy credential on every queued request.
func (e *upstreamError) kind() failureKind {
	code := codeFromBody(e.body)

	if e.status == http.StatusUnauthorized {
		return failureAuth
	}

	// An auth code only counts where the gateway actually rejected the credential:
	// inside a 200 stream or on a 403. A server-side failure must never evict one.
	if (e.status == http.StatusForbidden || e.status == http.StatusOK) && authCodes[code] {
		return failureAuth
	}

	if isQueueBody(e.body) || code == "10605" || e.status == http.StatusTooManyRequests {
		return failureThrottle
	}

	if quotaCodes[code] || e.status == http.StatusPaymentRequired {
		return failureQuota
	}

	if e.status == providerFailureStatus || e.status >= http.StatusInternalServerError {
		return failureTransient
	}

	return failureOther
}

// isAuthFailure reports whether this failure should evict the cached credential.
func (e *upstreamError) isAuthFailure() bool {
	return e.kind() == failureAuth
}

// mappedStatus is the status reported to axonhub.
//
// A queue answer is a throttle the pipeline should retry, and a provider failure is
// a server-side stumble, so both are mapped onto statuses axonhub treats as
// retryable. Everything else keeps the upstream status.
func (e *upstreamError) mappedStatus() int {
	switch e.kind() {
	case failureAuth:
		return http.StatusUnauthorized
	case failureThrottle:
		return http.StatusTooManyRequests
	case failureQuota:
		return http.StatusPaymentRequired
	case failureTransient:
		return http.StatusBadGateway
	case failureOther:
	}

	// A rejection announced inside a 200 stream still has to reach the caller as a
	// failure rather than as an empty success.
	if e.status >= 400 {
		return e.status
	}

	return http.StatusBadGateway
}

// retryAfterSeconds is the wait the upstream asked for, or 0 when it named none.
func (e *upstreamError) retryAfterSeconds() int {
	match := retryAfterPattern.FindStringSubmatch(strings.ReplaceAll(e.body, `\`, ""))
	if len(match) != 2 {
		return 0
	}

	seconds, err := strconv.Atoi(match[1])
	if err != nil || seconds <= 0 {
		return 0
	}

	return seconds
}

// isQueueBody reports whether a rejection body is Qoder's queue/limit answer.
func isQueueBody(body string) bool {
	if body == "" {
		return false
	}

	text := strings.ReplaceAll(body, `\`, "")
	for _, marker := range queueMarkers {
		if marker.MatchString(text) {
			return true
		}
	}

	return false
}

// isAuthStatus reports whether an HTTP-level failure should evict the cached credential.
func isAuthStatus(status int, body []byte) bool {
	return (&upstreamError{status: status, body: string(body)}).isAuthFailure()
}

// codeFromBody extracts the upstream business code from an error body.
func codeFromBody(body string) string {
	var payload struct {
		Code json.RawMessage `json:"code"`
	}

	if err := json.Unmarshal([]byte(body), &payload); err != nil || len(payload.Code) == 0 {
		return ""
	}

	var asString string
	if err := json.Unmarshal(payload.Code, &asString); err == nil {
		return asString
	}

	var asNumber json.Number
	if err := json.Unmarshal(payload.Code, &asNumber); err == nil {
		return asNumber.String()
	}

	return ""
}
