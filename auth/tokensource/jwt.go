package tokensource

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

type jwtClaims struct {
	ExpiresAt     *int64  `json:"exp"`
	EnvironmentID *string `json:"x-fme-envId"`
}

func newGrant(jwt string, response interface{}) (*Grant, error) {
	claims, err := decodeJWTClaims(jwt)
	if err != nil {
		return nil, err
	}
	if claims.ExpiresAt == nil {
		return nil, invalidTokenError(errors.New("missing exp claim"))
	}
	return &Grant{JWT: jwt, ExpiresAt: *claims.ExpiresAt, Response: response}, nil
}

// DecodeEnvironmentID decodes x-fme-envId from a JWT without verifying its signature.
func DecodeEnvironmentID(jwt string) (string, error) {
	claims, err := decodeJWTClaims(jwt)
	if err != nil {
		return "", err
	}
	if claims.EnvironmentID == nil || *claims.EnvironmentID == "" {
		return "", invalidTokenError(errors.New("missing x-fme-envId claim"))
	}
	return *claims.EnvironmentID, nil
}

func decodeJWTClaims(jwt string) (*jwtClaims, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, invalidTokenError(errors.New("JWT must have three parts"))
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return nil, invalidTokenError(err)
		}
	}

	var claims jwtClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, invalidTokenError(err)
	}
	return &claims, nil
}

func invalidTokenError(cause error) *AuthError {
	return &AuthError{Reason: "invalid_token", Retryable: false, Cause: cause}
}
