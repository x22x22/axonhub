package contexts

// GinKeyExpectedClientError is the gin.Context key a handler sets when a 4xx
// response is the intended protocol answer rather than a gateway failure.
//
// The access log middleware reads it to keep by-design refusals out of the error
// stream, so a configured behaviour (for example the Qoder gateway refusing an
// optional endpoint) does not look like an incident. A request that also recorded
// errors is still logged at error level.
const GinKeyExpectedClientError = "axonhub.expected_client_error"
