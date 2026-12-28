// Package tokensource provides a single-flight cache for Large Segments auth grants.
package tokensource

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/splitio/go-toolkit/v5/logging"
)

const refreshMargin = 60 * time.Second

// AuthFunc obtains a JWT and an opaque auth response. Implementations should return
// an AuthError when the failure reason and retryability are known.
type AuthFunc func() (jwt string, response interface{}, err error)

// Grant is an immutable auth grant. ExpiresAt is seconds since the Unix epoch,
// decoded from the JWT exp claim without verifying the token.
type Grant struct {
	JWT       string
	ExpiresAt int64
	Response  interface{}
}

// String redacts the JWT and omits the opaque response, which can also contain the JWT.
func (g Grant) String() string {
	return fmt.Sprintf("Grant{JWT:[REDACTED] ExpiresAt:%d}", g.ExpiresAt)
}

// GoString redacts the JWT when a grant is formatted with %#v.
func (g Grant) GoString() string {
	return g.String()
}

// AuthError describes an auth failure without including credentials in its message.
type AuthError struct {
	Reason    string
	Retryable bool
	Cause     error
}

// Error returns the non-sensitive failure reason.
func (e *AuthError) Error() string {
	return e.Reason
}

// Unwrap returns the underlying cause for errors.Is and errors.As.
func (e *AuthError) Unwrap() error {
	return e.Cause
}

// Option configures a TokenSource.
type Option func(*TokenSource)

// WithClock replaces the clock, primarily for deterministic expiry tests.
func WithClock(now func() time.Time) Option {
	return func(source *TokenSource) {
		if now != nil {
			source.now = now
		}
	}
}

// WithLogger sets the logger used for non-sensitive refresh diagnostics.
func WithLogger(logger logging.LoggerInterface) Option {
	return func(source *TokenSource) {
		if logger != nil {
			source.logger = logger
		}
	}
}

type callbackHolder struct {
	callback func()
}

type authFlight struct {
	done  chan struct{}
	grant *Grant
	err   error
}

func (f *authFlight) wait() (*Grant, error) {
	<-f.done
	return f.grant, f.err
}

// TokenSource caches the latest grant and shares concurrent auth calls.
type TokenSource struct {
	mutex     sync.Mutex
	auth      AuthFunc
	now       func() time.Time
	logger    logging.LoggerInterface
	current   *Grant
	flight    *authFlight
	onRefresh atomic.Value
}

// New builds a TokenSource. The source does not inspect the opaque auth response
// and never schedules refreshes or retries on its own.
func New(auth AuthFunc, options ...Option) *TokenSource {
	if auth == nil {
		panic("tokensource: nil AuthFunc")
	}

	source := &TokenSource{
		auth:   auth,
		now:    time.Now,
		logger: logging.NewLogger(&logging.LoggerOptions{LogLevel: logging.LevelNone}),
	}
	source.onRefresh.Store(callbackHolder{callback: func() {}})
	for _, option := range options {
		option(source)
	}
	return source
}

// Current returns the cached grant, refreshing it when it expires within the
// strict 60-second margin.
func (s *TokenSource) Current() (*Grant, error) {
	s.mutex.Lock()
	if s.current != nil && !s.expiresWithinMargin(s.current) {
		current := s.current
		s.mutex.Unlock()
		return current, nil
	}

	trigger := "initial"
	if s.current != nil {
		trigger = "expiry"
	}
	if flight := s.flight; flight != nil {
		s.mutex.Unlock()
		return flight.wait()
	}
	flight := s.startFlightLocked()
	s.mutex.Unlock()
	return s.executeFlight(flight, trigger)
}

// Refresh conditionally refreshes stale after a caller receives a 401. If a
// concurrent call already installed a newer grant, that grant is returned
// without another auth call.
func (s *TokenSource) Refresh(stale *Grant) (*Grant, error) {
	if stale == nil {
		return nil, &AuthError{Reason: "invalid_argument", Retryable: false}
	}

	s.mutex.Lock()
	if s.current != nil && s.current.ExpiresAt > stale.ExpiresAt {
		current := s.current
		s.mutex.Unlock()
		return current, nil
	}

	var grant *Grant
	var err error
	if flight := s.flight; flight != nil {
		s.mutex.Unlock()
		grant, err = flight.wait()
	} else {
		flight := s.startFlightLocked()
		s.mutex.Unlock()
		grant, err = s.executeFlight(flight, "401")
	}
	if err != nil {
		return nil, err
	}
	if grant == stale || grant.ExpiresAt <= stale.ExpiresAt {
		return nil, &AuthError{Reason: "stale_token", Retryable: true}
	}
	return grant, nil
}

// OnRefresh sets the callback invoked once after each successful auth call.
// It is safe to replace the callback while refreshes are in progress.
func (s *TokenSource) OnRefresh(callback func()) {
	if callback == nil {
		panic("tokensource: nil refresh callback")
	}
	s.onRefresh.Store(callbackHolder{callback: callback})
}

func (s *TokenSource) expiresWithinMargin(grant *Grant) bool {
	return time.Unix(grant.ExpiresAt, 0).Sub(s.now()) < refreshMargin
}

func (s *TokenSource) startFlightLocked() *authFlight {
	flight := &authFlight{done: make(chan struct{})}
	s.flight = flight
	return flight
}

func (s *TokenSource) executeFlight(flight *authFlight, trigger string) (*Grant, error) {
	jwt, response, err := s.auth()
	if err != nil {
		var authError *AuthError
		if errors.As(err, &authError) {
			err = authError
		} else {
			err = &AuthError{Reason: "network", Retryable: true, Cause: err}
		}
	}

	var fetched *Grant
	if err == nil {
		fetched, err = newGrant(jwt, response)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()
	if err != nil {
		flight.err = err
	} else {
		if s.current == nil || fetched.ExpiresAt > s.current.ExpiresAt {
			s.current = fetched
		}
		flight.grant = s.current
		s.logger.Info(fmt.Sprintf("Token grant fetched with expires_at=%d after %s", fetched.ExpiresAt, trigger))
		s.notifyRefresh()
	}
	s.flight = nil
	close(flight.done)
	return flight.grant, flight.err
}

func (s *TokenSource) notifyRefresh() {
	callback := s.onRefresh.Load().(callbackHolder).callback
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Warning("Token refresh callback failed: ", recovered)
		}
	}()
	callback()
}
