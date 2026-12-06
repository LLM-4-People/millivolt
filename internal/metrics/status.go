package metrics

import "net/http"

// StatusForClass returns the canonical display status for an error class. It
// is a display convention for a failure hidden behind a committed 2xx, not a
// claim that the upstream sent that HTTP status; a caller that observed an
// exact upstream status always prefers it. 502 is the proxy's committed-200
// failure convention for the upstream, content and proxy families.
func StatusForClass(c ErrorClass) int {
	switch c {
	case ClassRateLimit, ClassQuota:
		return http.StatusTooManyRequests
	case ClassClientError:
		return http.StatusBadRequest
	case ClassTimeout:
		return http.StatusGatewayTimeout
	case ClassUnavailable, ClassUnreachable, ClassContent, ClassProxy, ClassUpstream:
		return http.StatusBadGateway
	case ClassCanceled:
		return StatusClientClosedRequest
	}
	return 0
}

// InBandStatusFor derives the effective status of a committed 2xx (or a typed
// 499) whose outcome was carried in-band. It returns 0 when the wire status is
// the whole truth, so a clean success, a real relayed error status and a
// transport failure never acquire a second status. The canonical classifier
// decides, so a rate-limit class displays as 429 even when the provider
// announced it with a different code or status.
func InBandStatusFor(status int, typ, code string) int {
	if (status < 200 || status >= 300) && status != StatusClientClosedRequest {
		return 0
	}
	if typ == "" && code == "" {
		return 0
	}
	local := typ != "" && IsLocalErrorType(typ)
	return StatusForClass(Classify(ErrorFacts{Status: status, Type: typ, Code: code, Local: local}))
}

// EffectiveStatus is the status the dashboard presents for a finalized
// request: the in-band status when one was recorded, otherwise the wire
// status. StatusCode itself stays the real client-visible HTTP status.
func (r *Record) EffectiveStatus() int {
	if r.InBandStatus != 0 {
		return r.InBandStatus
	}
	return r.StatusCode
}
