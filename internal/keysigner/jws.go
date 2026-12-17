// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
)

type DPoPHeader struct {
	Typ string    `json:"typ"`
	Alg string    `json:"alg"`
	JWK PublicJWK `json:"jwk"`
	X5C [][]byte  `json:"x5c,omitempty"`
}

// CompactPayload holds the exact JSON payload encoded for compact JWS signing.
type CompactPayload string

func NewCompactPayload(payload json.RawMessage) (CompactPayload, error) {
	if !json.Valid(payload) || bytes.TrimSpace(payload)[0] != '{' {
		return "", errors.New("DPoP proof payload must be a JSON object")
	}
	return CompactPayload(base64.RawURLEncoding.EncodeToString(payload)), nil
}

func (p CompactPayload) Sign(header DPoPHeader, sign func([]byte) ([]byte, error)) (string, error) {
	raw, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(raw) + "." + string(p)
	sig, err := sign([]byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
