package firehydrant

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	retryablehttp "github.com/hashicorp/go-retryablehttp"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"golang.org/x/time/rate"
)

type httpClient struct {
	client *retryablehttp.Client
}

func newHttpClient(baseURL *url.URL, maxRetries int, userAgent string) *httpClient {
	client := retryablehttp.NewClient()
	client.RetryMax = maxRetries
	client.ErrorHandler = retryablehttp.PassthroughErrorHandler
	client.Logger = nil
	client.RequestLogHook = func(_ retryablehttp.Logger, req *http.Request, attempt int) {
		tflog.Debug(req.Context(), "firehydrant API request", map[string]interface{}{
			"method":  req.Method,
			"url":     req.URL,
			"attempt": attempt,
		})
	}
	client.ResponseLogHook = func(_ retryablehttp.Logger, resp *http.Response) {
		tflog.Debug(resp.Request.Context(), "firehydrant API response", map[string]interface{}{
			"method": resp.Request.Method,
			"url":    resp.Request.URL,
			"status": resp.StatusCode,
		})
	}
	client.HTTPClient.Transport = newRateLimitedTransport(baseURL, userAgent)
	client.CheckRetry = func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		if resp != nil && resp.StatusCode == http.StatusInternalServerError {
			return false, nil
		}
		return retryablehttp.DefaultRetryPolicy(ctx, resp, err)
	}

	return &httpClient{
		client: client,
	}
}

func (hc *httpClient) Do(req *http.Request) (*http.Response, error) {
	r, err := retryablehttp.FromRequest(req)
	if err != nil {
		return nil, err
	}

	return hc.client.Do(r)
}

var expensiveEndpoints = map[string][]string{
	"/services": {http.MethodGet},
	"/teams":    {http.MethodGet},
}

const expensiveEndpointsRateLimitBudget = .9

type rateLimitedTransport struct {
	baseURL   *url.URL
	userAgent string

	commonLimiter    *rate.Limiter
	expensiveLimiter *rate.Limiter
}

func newRateLimitedTransport(baseURL *url.URL, userAgent string) http.RoundTripper {
	return &rateLimitedTransport{
		baseURL:          baseURL,
		userAgent:        userAgent,
		commonLimiter:    rate.NewLimiter(rate.Every(time.Minute/60000), 1),
		expensiveLimiter: rate.NewLimiter(rate.Every(5*time.Second/10)*expensiveEndpointsRateLimitBudget, 1),
	}
}

func (r *rateLimitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", r.userAgent)

	basePath := "/v1"
	if r.baseURL != nil {
		basePath = strings.TrimSuffix(r.baseURL.Path, "/")
	}

	path := strings.TrimPrefix(req.URL.Path, basePath)

	if slices.Contains(expensiveEndpoints[path], req.Method) {
		if err := r.expensiveLimiter.Wait(req.Context()); err != nil {
			return nil, fmt.Errorf("error waiting for client rate limiter: %w", err)
		}
	} else if err := r.commonLimiter.Wait(req.Context()); err != nil {
		return nil, fmt.Errorf("error waiting for client rate limiter: %w", err)
	}

	return http.DefaultTransport.RoundTrip(req)
}
