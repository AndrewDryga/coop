package workerconnector

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
)

// ForwardControllerTools is a single POST to the worker's own authenticated
// controller. No URL component or header is copied from a workload request.
func (t *HTTPTransport) ForwardControllerTools(ctx context.Context, endpoint, token string, body []byte) (*http.Response, error) {
	target := t.baseURL.ResolveReference(&url.URL{Path: "/v1/state-tools/mcp"})
	if target.Scheme != "https" || endpoint != target.String() || token == "" {
		return nil, errors.New("controller tools binding refused")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientFor(ctx)
	if err != nil {
		return nil, err
	}
	// Tool calls can outlive an ordinary poll timeout. As for model streams,
	// bind to the request lifetime and never follow a redirect or replay a call.
	transport, ok := client.Transport.(workerRoundTripper)
	if !ok {
		return nil, errors.New("authenticated worker transport required")
	}
	resp, err := forwardModelStream(req, transport)
	if err != nil {
		return nil, errors.New("controller tools unavailable")
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Body.Close()
		return nil, errors.New("controller tools redirect refused")
	}
	return resp, nil
}
