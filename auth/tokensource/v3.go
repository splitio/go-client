package tokensource

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultAuthServiceURL is used when no custom auth service is configured.
	DefaultAuthServiceURL = "https://auth.split.io"
	v3AuthPath            = "/api/v3/auth"
	authCapabilities      = "flags-ss,large-segments"
	defaultHTTPTimeout    = 30 * time.Second
)

// V3AuthClient calls the v3 auth endpoint. It does not retry requests.
type V3AuthClient struct {
	apiKey         string
	authServiceURL string
	httpClient     *http.Client
}

// NewV3AuthClient builds a v3 auth client. authServiceURL is a base URL, using
// the same convention as the existing v1 client. A nil HTTP client uses a
// client with the standard SDK timeout.
func NewV3AuthClient(apiKey string, authServiceURL string, httpClient *http.Client) *V3AuthClient {
	if authServiceURL == "" {
		authServiceURL = DefaultAuthServiceURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &V3AuthClient{apiKey: apiKey, authServiceURL: authServiceURL, httpClient: httpClient}
}

// Authenticate obtains a JWT and returns the raw JSON response as an opaque value.
func (c *V3AuthClient) Authenticate() (string, interface{}, error) {
	request, err := newV3AuthRequest(c.apiKey, c.authServiceURL)
	if err != nil {
		return "", nil, &AuthError{Reason: "invalid_argument", Retryable: false, Cause: err}
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		return "", nil, &AuthError{Reason: "network", Retryable: true, Cause: err}
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError
		return "", nil, &AuthError{Reason: fmt.Sprintf("http_%d", response.StatusCode), Retryable: retryable}
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", nil, &AuthError{Reason: "network", Retryable: true, Cause: err}
	}
	var envelope struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", nil, &AuthError{Reason: "invalid_response", Retryable: false, Cause: err}
	}
	if envelope.Token == "" {
		return "", nil, &AuthError{Reason: "invalid_response", Retryable: false, Cause: fmt.Errorf("missing token")}
	}
	return envelope.Token, json.RawMessage(body), nil
}

// newV3AuthRequest is the single location that owns the provisional v3 path,
// empty request body, and required capabilities while backend Q3 is finalized.
func newV3AuthRequest(apiKey string, authServiceURL string) (*http.Request, error) {
	endpoint, err := url.Parse(authServiceURL)
	if err != nil {
		return nil, err
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + v3AuthPath
	query := endpoint.Query()
	query.Set("capabilities", authCapabilities)
	endpoint.RawQuery = query.Encode()

	request, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)
	return request, nil
}
