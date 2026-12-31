package gm

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"

	"go.mau.fi/util/exhttp"
)

// libgm repeats a request up to three times when Google answers with a server
// error. For a text that is dangerous: the first try may have gone through.
// once marks a context so that its request goes out at most one time.

type onceKey struct{}

func once(ctx context.Context) context.Context {
	return context.WithValue(ctx, onceKey{}, new(atomic.Bool))
}

var errServer = errors.New("Google's server had a problem")

type onceTransport struct{ http.RoundTripper }

func (t onceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	used, ok := r.Context().Value(onceKey{}).(*atomic.Bool)
	if !ok {
		return t.RoundTripper.RoundTrip(r)
	}
	if used.Swap(true) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, errServer
	}
	resp, err := t.RoundTripper.RoundTrip(r)
	if err == nil && resp.StatusCode >= 500 {
		resp.Body.Close()
		return nil, errServer // an error, not a response, so libgm doesn't try again
	}
	return resp, err
}

// CloseIdleConnections passes the call on, as http.Client expects.
func (t onceTransport) CloseIdleConnections() {
	if c, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// httpSettings are libgm's usual settings plus onceTransport.
func httpSettings() exhttp.ClientSettings {
	s := exhttp.SensibleClientSettings
	s.TransportOverride = func(cs exhttp.ClientSettings) http.RoundTripper {
		return onceTransport{cs.Configure(&http.Transport{})}
	}
	return s
}
