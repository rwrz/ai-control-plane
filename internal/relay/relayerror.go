package relay

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
)

// HeaderRelayError marks a response the relay wrote itself, as opposed to one
// it passed through from the provider. Without it a 503 "relay has no key" and
// a 503 from Google look identical, and a caller that falls back to the
// provider directly cannot tell "the provider never saw this" from "it did".
//
// The values are a contract with callers; never rename one.
const HeaderRelayError = "X-Relay-Error"

// Reasons where the provider never received the request: safe to send it
// straight to the provider instead.
const (
	RelayErrUnauthorized    = "unauthorized"     // 401: caller key missing or wrong
	RelayErrUnknownProvider = "unknown_provider" // 404: no such /v1/relay/<provider>
	RelayErrNoCredential    = "no_credential"    // 503: relay holds no key for the provider
	// 502: the connection to the provider could not be opened.
	RelayErrUpstreamDial = "upstream_dial"
)

// Reasons where the provider may have received, processed and billed the
// request: do not repeat it.
const (
	// 502: the round trip failed after the request may have been sent, or the
	// response could not be read.
	RelayErrUpstream = "upstream_error"
	// 500: the server could not hijack the connection for a WebSocket.
	RelayErrWebSocketUnsupported = "websocket_unsupported"
)

func relayError(w http.ResponseWriter, status int, reason, msg string) {
	w.Header().Set(HeaderRelayError, reason)
	http.Error(w, msg, status)
}

// isDialError reports a failure to connect at all, which is the only transport
// failure that proves the provider never saw the request. Anything later — a
// reset mid-response, a TLS error after the handshake started — might have
// been processed, and is reported as RelayErrUpstream.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// logUnmetered states that a successful call produced no ledger row because
// the extractor found no usage in it. The message is fixed so an alert can
// count it; a provider that changes its usage shape shows up here first.
func (p *Provider) logUnmetered(path string, meta Meta, streamed bool) {
	p.log.Warn(MsgUnmetered,
		slog.String("path", path), slog.String("tenant", meta.Tenant),
		slog.String("module", meta.Module), slog.String("feature", meta.Feature),
		slog.Bool("stream", streamed))
}

// MsgUnmetered is the stable log message for a 200 that wrote no usage row.
const MsgUnmetered = "unmetered response: 200 carried no usage"
