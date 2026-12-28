package tokensource

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
)

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	return c.now
}

func fixedClock(epochSeconds int64) func() time.Time {
	return func() time.Time { return time.Unix(epochSeconds, 0) }
}

func TestCurrentUsesStrictExpiryMarginAndPreservesOpaqueResponse(t *testing.T) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	var calls int32
	var callbacks int32
	source := New(func() (string, interface{}, error) {
		call := atomic.AddInt32(&calls, 1)
		expiresAt := int64(2000)
		if call == 1 {
			expiresAt = 1000
		}
		return testJWT(expiresAt), fmt.Sprintf("response-%d", call), nil
	}, WithClock(clock.Now))
	source.OnRefresh(func() { atomic.AddInt32(&callbacks, 1) })

	initial, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	clock.now = time.Unix(940, 0)
	current, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current != initial {
		t.Fatal("grant refreshed when exactly 60 seconds remained")
	}

	clock.now = time.Unix(941, 0)
	refreshed, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ExpiresAt != 2000 || refreshed.Response != "response-2" {
		t.Fatalf("unexpected refreshed grant: %+v", refreshed)
	}
	if calls != 2 || callbacks != 2 {
		t.Fatalf("auth calls=%d callbacks=%d, want 2 and 2", calls, callbacks)
	}
}

func TestFiftyConcurrentRefreshCallsShareOneAuthCall(t *testing.T) {
	const goroutines = 50
	var calls int32
	var callbacks int32
	entered := make(chan struct{})
	release := make(chan struct{})
	source := New(func() (string, interface{}, error) {
		call := atomic.AddInt32(&calls, 1)
		if call == 2 {
			close(entered)
			<-release
		}
		return testJWT(2000 + int64(call)), call, nil
	}, WithClock(fixedClock(0)))
	source.OnRefresh(func() { atomic.AddInt32(&callbacks, 1) })

	stale, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}

	var ready sync.WaitGroup
	var done sync.WaitGroup
	ready.Add(goroutines)
	done.Add(goroutines)
	start := make(chan struct{})
	grants := make([]*Grant, goroutines)
	errorsByCall := make([]error, goroutines)
	for index := 0; index < goroutines; index++ {
		go func(index int) {
			defer done.Done()
			ready.Done()
			<-start
			grants[index], errorsByCall[index] = source.Refresh(stale)
		}(index)
	}
	ready.Wait()
	close(start)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("auth call did not start")
	}
	close(release)
	done.Wait()

	if calls != 2 {
		t.Fatalf("total auth calls=%d, want 1 initial and 1 refresh", calls)
	}
	if callbacks != 2 {
		t.Fatalf("callbacks=%d, want 2", callbacks)
	}
	for index := 0; index < goroutines; index++ {
		if errorsByCall[index] != nil {
			t.Fatalf("refresh %d failed: %v", index, errorsByCall[index])
		}
		if grants[index] != grants[0] || grants[index].ExpiresAt != 2002 {
			t.Fatalf("refresh %d did not share the refreshed grant", index)
		}
	}
}

func TestRefreshReturnsNewerGrantWithoutAuth(t *testing.T) {
	var calls int32
	source := New(func() (string, interface{}, error) {
		call := atomic.AddInt32(&calls, 1)
		return testJWT(2000 + int64(call)), call, nil
	}, WithClock(fixedClock(0)))

	stale, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	newer, err := source.Refresh(stale)
	if err != nil {
		t.Fatal(err)
	}
	current, err := source.Refresh(stale)
	if err != nil {
		t.Fatal(err)
	}
	if current != newer || calls != 2 {
		t.Fatalf("conditional refresh made %d total auth calls or returned an older grant", calls)
	}
}

func TestOlderOrEqualGrantDoesNotReplaceCurrent(t *testing.T) {
	var calls int32
	source := New(func() (string, interface{}, error) {
		call := atomic.AddInt32(&calls, 1)
		expiresAt := int64(2000)
		if call == 2 {
			expiresAt = 1000
		}
		return testJWT(expiresAt), call, nil
	}, WithClock(fixedClock(0)))

	initial, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := source.Refresh(initial)
		var authError *AuthError
		if !errors.As(err, &authError) || authError.Reason != "stale_token" || !authError.Retryable {
			t.Fatalf("refresh error=%v, want retryable stale_token AuthError", err)
		}
	}
	current, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	if current != initial || calls != 3 {
		t.Fatalf("older grant replaced current or unexpected auth calls=%d", calls)
	}
}

func TestAuthFailureIsNotRetriedAndPreservesAuthError(t *testing.T) {
	var calls int32
	var callbacks int32
	cause := errors.New("connection failed")
	expected := &AuthError{Reason: "network", Retryable: true, Cause: cause}
	source := New(func() (string, interface{}, error) {
		atomic.AddInt32(&calls, 1)
		return "", nil, expected
	})
	source.OnRefresh(func() { atomic.AddInt32(&callbacks, 1) })

	_, err := source.Current()
	var authError *AuthError
	if !errors.As(err, &authError) || authError != expected {
		t.Fatalf("error=%v, want original AuthError", err)
	}
	if !errors.Is(err, cause) || !authError.Retryable || authError.Reason != "network" {
		t.Fatalf("unexpected AuthError: %+v", authError)
	}
	if calls != 1 || callbacks != 0 {
		t.Fatalf("auth calls=%d callbacks=%d, want 1 and 0", calls, callbacks)
	}
}

func TestCallbackFailureAndLogsDoNotExposeTokens(t *testing.T) {
	const tokenSignature = "secret-token-signature"
	var output bytes.Buffer
	logger := logging.NewLogger(&logging.LoggerOptions{
		LogLevel:      logging.LevelAll,
		InfoWriter:    &output,
		WarningWriter: &output,
	})
	source := New(func() (string, interface{}, error) {
		return testJWT(2000) + tokenSignature, nil, nil
	}, WithClock(fixedClock(0)), WithLogger(logger))
	source.OnRefresh(func() { panic("callback failed") })

	grant, err := source.Current()
	if err != nil {
		t.Fatal(err)
	}
	logs := output.String()
	if !strings.Contains(logs, "expires_at=2000") || !strings.Contains(logs, "after initial") || !strings.Contains(logs, "callback failed") {
		t.Fatalf("missing refresh diagnostics: %s", logs)
	}
	if strings.Contains(logs, grant.JWT) || strings.Contains(logs, tokenSignature) {
		t.Fatalf("logs exposed token: %s", logs)
	}
	if strings.Contains(fmt.Sprint(grant), grant.JWT) || strings.Contains(fmt.Sprintf("%#v", grant), grant.JWT) {
		t.Fatal("grant formatting exposed token")
	}
}

func TestMalformedTokenIsNonRetryable(t *testing.T) {
	tests := map[string]string{
		"wrong_parts":  "header.payload",
		"bad_base64":   "header.%%%.signature",
		"bad_json":     "e30.bm90LWpzb24.signature",
		"missing_exp":  unsignedJWT("{}"),
		"fraction_exp": unsignedJWT(`{"exp":1.5}`),
	}
	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			source := New(func() (string, interface{}, error) { return token, nil, nil })
			_, err := source.Current()
			var authError *AuthError
			if !errors.As(err, &authError) || authError.Reason != "invalid_token" || authError.Retryable {
				t.Fatalf("error=%v, want non-retryable invalid_token", err)
			}
		})
	}
}

func TestDecodeEnvironmentIDWithoutVerification(t *testing.T) {
	token := unsignedJWT(`{"x-fme-envId":"env-123"}`)
	environmentID, err := DecodeEnvironmentID(token)
	if err != nil {
		t.Fatal(err)
	}
	if environmentID != "env-123" {
		t.Fatalf("environment ID=%q", environmentID)
	}

	parts := strings.Split(token, ".")
	paddedToken := parts[0] + "." + base64.URLEncoding.EncodeToString([]byte(`{"x-fme-envId":"env-padded"}`)) + ".signature"
	environmentID, err = DecodeEnvironmentID(paddedToken)
	if err != nil || environmentID != "env-padded" {
		t.Fatalf("padded token environment ID=%q, error=%v", environmentID, err)
	}

	_, err = DecodeEnvironmentID(unsignedJWT(`{"exp":2000}`))
	var authError *AuthError
	if !errors.As(err, &authError) || authError.Reason != "invalid_token" || authError.Retryable {
		t.Fatalf("missing environment error=%v", err)
	}
}

func testJWT(expiresAt int64) string {
	return unsignedJWT(fmt.Sprintf(`{"exp":%d}`, expiresAt))
}

func unsignedJWT(claims string) string {
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
}
