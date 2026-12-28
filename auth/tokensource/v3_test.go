package tokensource

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestV3AuthClientRequestAndOpaqueResponse(t *testing.T) {
	token := testJWT(2000)
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		atomic.AddInt32(&calls, 1)
		if request.Method != http.MethodGet {
			t.Errorf("method=%s, want GET", request.Method)
		}
		if request.URL.Path != "/custom/api/v3/auth" {
			t.Errorf("path=%q", request.URL.Path)
		}
		if request.URL.Query().Get("existing") != "yes" || request.URL.Query().Get("capabilities") != "flags-ss,large-segments" {
			t.Errorf("query=%q", request.URL.RawQuery)
		}
		if request.Header.Get("Authorization") != "Bearer sdk-key" {
			t.Errorf("authorization header=%q", request.Header.Get("Authorization"))
		}
		body, err := io.ReadAll(request.Body)
		if err != nil || len(body) != 0 {
			t.Errorf("request body=%q, error=%v", body, err)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"token":"` + token + `","config":{"streaming":{"enabled":false}}}`))
	}))
	defer server.Close()

	client := NewV3AuthClient("sdk-key", server.URL+"/custom?existing=yes", server.Client())
	source := New(client.Authenticate)
	grant, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	if grant.JWT != token || grant.ExpiresAt != 2000 || calls != 1 {
		t.Fatalf("grant=%+v auth calls=%d", grant, calls)
	}
	raw, ok := grant.Response.(json.RawMessage)
	if !ok {
		t.Fatalf("response type=%T, want json.RawMessage", grant.Response)
	}
	var decoded struct {
		Config struct {
			Streaming struct {
				Enabled bool `json:"enabled"`
			} `json:"streaming"`
		} `json:"config"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Config.Streaming.Enabled {
		t.Fatal("opaque response was not preserved")
	}
}

func TestV3AuthClientStatusErrors(t *testing.T) {
	tests := []struct {
		status    int
		retryable bool
	}{
		{status: http.StatusBadRequest, retryable: false},
		{status: http.StatusUnauthorized, retryable: false},
		{status: http.StatusForbidden, retryable: false},
		{status: http.StatusTooManyRequests, retryable: true},
		{status: http.StatusInternalServerError, retryable: true},
		{status: http.StatusServiceUnavailable, retryable: true},
	}
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			var calls int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				atomic.AddInt32(&calls, 1)
				writer.WriteHeader(test.status)
			}))
			defer server.Close()

			client := NewV3AuthClient("sdk-key", server.URL, server.Client())
			_, _, err := client.Authenticate()
			var authError *AuthError
			if !errors.As(err, &authError) {
				t.Fatalf("error=%v, want AuthError", err)
			}
			expectedReason := fmt.Sprintf("http_%d", test.status)
			if authError.Reason != expectedReason {
				t.Fatalf("reason=%q, want %q", authError.Reason, expectedReason)
			}
			if authError.Retryable != test.retryable || calls != 1 {
				t.Fatalf("retryable=%t calls=%d", authError.Retryable, calls)
			}
		})
	}
}

func TestV3AuthClientInvalidResponses(t *testing.T) {
	for _, body := range []string{"{", "{}", `{"token":""}`} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = writer.Write([]byte(body))
			}))
			defer server.Close()

			client := NewV3AuthClient("sdk-key", server.URL, server.Client())
			_, _, err := client.Authenticate()
			var authError *AuthError
			if !errors.As(err, &authError) || authError.Reason != "invalid_response" || authError.Retryable {
				t.Fatalf("error=%v, want non-retryable invalid_response", err)
			}
		})
	}
}

func TestV3AuthClientNetworkFailureIsRetryable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {}))
	client := NewV3AuthClient("sdk-key", server.URL, server.Client())
	server.Close()

	_, _, err := client.Authenticate()
	var authError *AuthError
	if !errors.As(err, &authError) || authError.Reason != "network" || !authError.Retryable {
		t.Fatalf("error=%v, want retryable network AuthError", err)
	}
}
