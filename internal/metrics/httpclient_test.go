package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func testClient(t *testing.T, next http.RoundTripper) (*http.Client, *HTTPClientMetrics) {
	t.Helper()
	m := NewHTTPClientMetrics(prometheus.NewRegistry())
	return &http.Client{Transport: m.InstrumentTransport(next)}, m
}

func TestInstrumentTransportCountsRequestsPerHostMethodAndCode(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	keystone := httptest.NewServer(handler)
	defer keystone.Close()
	designate := httptest.NewServer(handler)
	defer designate.Close()

	c, m := testClient(t, http.DefaultTransport)

	for _, req := range []struct{ method, url string }{
		{http.MethodPost, keystone.URL + "/v3/auth/tokens"},
		{http.MethodGet, designate.URL + "/v2/zones"},
		{http.MethodGet, designate.URL + "/v2/zones/x"},
		{http.MethodDelete, designate.URL + "/v2/zones/x"},
	} {
		r, err := http.NewRequest(req.method, req.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}

	for _, tc := range []struct {
		host, method, code string
		want               float64
	}{
		{keystone.Listener.Addr().String(), "post", "200", 1},
		{designate.Listener.Addr().String(), "get", "200", 2},
		{designate.Listener.Addr().String(), "delete", "500", 1},
	} {
		got := testutil.ToFloat64(m.requests.WithLabelValues(tc.host, tc.code, tc.method))
		if got != tc.want {
			t.Errorf("requests{host=%s,method=%s,code=%s} = %v, want %v", tc.host, tc.method, tc.code, got, tc.want)
		}
	}

	if n := testutil.CollectAndCount(m.duration); n != 3 {
		t.Errorf("duration series = %d, want 3", n)
	}
	if n := testutil.CollectAndCount(m.errors); n != 0 {
		t.Errorf("error series = %d, want 0 when every request got a response", n)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("boom")
}

func TestInstrumentTransportCountsTransportErrors(t *testing.T) {
	c, m := testClient(t, failingTransport{})

	if _, err := c.Get("http://designate.invalid/v2/zones"); err == nil {
		t.Fatal("expected error")
	}

	if got := testutil.ToFloat64(m.errors.WithLabelValues("designate.invalid", "get")); got != 1 {
		t.Errorf("errors = %v, want 1", got)
	}
	if n := testutil.CollectAndCount(m.requests); n != 0 {
		t.Errorf("requests series after transport error = %d, want 0", n)
	}
	if got := testutil.ToFloat64(m.inFlight.WithLabelValues("designate.invalid")); got != 0 {
		t.Errorf("in-flight = %v, want 0 after completion", got)
	}
}

func TestInstrumentTransportCountsRefusedConnections(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()

	c, m := testClient(t, http.DefaultTransport)
	if _, err := c.Get(u.String()); err == nil {
		t.Fatal("expected error")
	}
	if got := testutil.ToFloat64(m.errors.WithLabelValues(u.Host, "get")); got != 1 {
		t.Errorf("errors = %v, want 1", got)
	}
}
