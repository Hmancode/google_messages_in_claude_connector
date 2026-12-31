package gm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/util/exhttp"
)

func TestWritesGoOutOnce(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { n++; w.WriteHeader(504) }))
	defer srv.Close()
	s := httpSettings()
	c := http.Client{Transport: s.TransportOverride(exhttp.SensibleClientSettings)}
	post := func(ctx context.Context) error {
		r, _ := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader("x"))
		resp, err := c.Do(r)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		return err
	}
	ctx := once(context.Background())
	for range 3 {
		if post(ctx) == nil {
			t.Fatal("a server error must be an error, or libgm repeats the send")
		}
	}
	if n != 1 {
		t.Fatalf("sent %d times", n)
	}
	if err := post(context.Background()); err != nil || n != 2 {
		t.Fatalf("other requests must be left alone: %v", err)
	}
}
