package firehydrant

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

func blockedLimiter() *rate.Limiter { return rate.NewLimiter(rate.Every(time.Hour), 0) }

func openLimiter() *rate.Limiter { return rate.NewLimiter(rate.Inf, 0) }

func TestRateLimitedTransport_LimiterSelection(t *testing.T) {
	tests := []struct {
		Name            string
		Method          string
		Path            string
		ExpectExpensive bool
	}{
		{
			Name:            "GET services",
			Method:          http.MethodGet,
			Path:            "/v1/services",
			ExpectExpensive: true,
		},
		{
			Name:            "GET teams",
			Method:          http.MethodGet,
			Path:            "/v1/teams",
			ExpectExpensive: true,
		},
		{
			Name:            "GET teams with query string",
			Method:          http.MethodGet,
			Path:            "/v1/teams?query=foo",
			ExpectExpensive: true,
		},
		{
			Name:            "POST teams",
			Method:          http.MethodPost,
			Path:            "/v1/teams",
			ExpectExpensive: false,
		},
		{
			Name:            "DELETE services",
			Method:          http.MethodDelete,
			Path:            "/v1/services",
			ExpectExpensive: false,
		},
		{
			Name:            "GET single team",
			Method:          http.MethodGet,
			Path:            "/v1/teams/123",
			ExpectExpensive: false,
		},
		{
			Name:            "GET other endpoint",
			Method:          http.MethodGet,
			Path:            "/v1/flux-capacitors",
			ExpectExpensive: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.Name, func(t *testing.T) {
			urlSuffixes := []string{"", "/"}
			for _, urlSuffix := range urlSuffixes {
				t.Run(fmt.Sprintf("with '%s' base url suffix", urlSuffix), func(t *testing.T) {
					var hits atomic.Int32
					ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						hits.Add(1)
						w.WriteHeader(http.StatusTeapot)
					}))
					defer ts.Close()

					baseURL, err := url.Parse(fmt.Sprintf("%s/v1%s", ts.URL, urlSuffix))
					require.NoError(t, err)

					transport := &rateLimitedTransport{baseURL: baseURL}
					if tt.ExpectExpensive {
						transport.commonLimiter = blockedLimiter()
						transport.expensiveLimiter = openLimiter()
					} else {
						transport.commonLimiter = openLimiter()
						transport.expensiveLimiter = blockedLimiter()
					}
					client := &http.Client{Transport: transport}

					req, err := http.NewRequestWithContext(context.Background(), tt.Method, fmt.Sprintf("%s%s", ts.URL, tt.Path), nil)
					require.NoError(t, err)

					resp, err := client.Do(req)
					if resp != nil {
						resp.Body.Close()
					}

					require.NoError(t, err)
					assert.EqualValues(t, 1, hits.Load())
				})
			}
		})
	}
}

func slowLimiter(burst int) *rate.Limiter { return rate.NewLimiter(rate.Every(time.Hour), burst) }

func TestRateLimitedTransport_BlocksWhenBudgetExhausted(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer ts.Close()

	baseURL, err := url.Parse(fmt.Sprintf("%s/v1", ts.URL))
	require.NoError(t, err)

	client := &http.Client{Transport: &rateLimitedTransport{
		baseURL:          baseURL,
		commonLimiter:    slowLimiter(2),
		expensiveLimiter: openLimiter(),
	}}

	get := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/flux-capacitors", ts.URL), nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		return err
	}

	require.NoError(t, get(context.Background()))
	require.NoError(t, get(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	err = get(ctx)

	require.Error(t, err)
	assert.ErrorContains(t, err, "error waiting for client rate limiter")
	assert.EqualValues(t, 2, hits.Load())
}

func TestHTTPClient_RetriesAreRateLimited(t *testing.T) {
	const maxRetries = 3

	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer ts.Close()

	limiter := slowLimiter(maxRetries + 1)

	baseURL, err := url.Parse(fmt.Sprintf("%s/v1", ts.URL))
	require.NoError(t, err)

	client := newHttpClient(baseURL, maxRetries, "test-agent")
	client.client.RetryWaitMin = time.Millisecond
	client.client.RetryWaitMax = time.Millisecond
	client.client.HTTPClient.Transport = &rateLimitedTransport{
		baseURL:          baseURL,
		userAgent:        "test-agent",
		commonLimiter:    limiter,
		expensiveLimiter: openLimiter(),
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s/v1/flux-capacitors", ts.URL), nil)
	require.NoError(t, err)

	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	assert.EqualValues(t, maxRetries+1, hits.Load())
	assert.False(t, limiter.Allow())
}
