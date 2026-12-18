// Package olxtest serves an http.Handler to an olx.Client in-process.
//
// Tests built on it cannot reach the network by construction: there is no
// socket, no DNS and no listener, so an OLX ban or an outage cannot affect them
// and a bug cannot send a real request. Requests keep their real olx.ua URLs,
// which means the production origin policy is exercised, not bypassed.
package olxtest

import (
	"net/http"
	"net/http/httptest"
)

// Transport returns a RoundTripper that calls h directly.
func Transport(h http.Handler) http.RoundTripper { return transport{h} }

// Forbidden is a handler that fails the test via fail if it is ever reached.
func Forbidden(fail func(format string, args ...any)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail("unexpected request to %s", r.URL)
		w.WriteHeader(http.StatusTeapot)
	})
}

type transport struct{ h http.Handler }

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, req)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}
