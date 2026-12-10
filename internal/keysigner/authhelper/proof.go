// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package authhelper

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	extcred "github.com/larksuite/cli/extension/credential"
	"github.com/larksuite/cli/internal/keysigner"
)

type Identity struct {
	ClientID       string            `json:"client_id"`
	CredentialType extcred.TokenType `json:"credential_type"`
}

type TokenRequest struct {
	Identity
	HTM            string `json:"htm"`
	HTU            string `json:"htu"`
	Nonce          string `json:"nonce,omitempty"`
	TokenOperation string `json:"token_operation"` // acquire or refresh
}

type ResourceRequest struct {
	Identity
	HTM         string `json:"htm"`
	HTU         string `json:"htu"`
	KID         string `json:"kid,omitempty"`
	Nonce       string `json:"nonce,omitempty"`
	AccessToken string `json:"-"`
}

type createClientAssertionAndDPoPParams struct {
	TokenRequest
	Scene string `json:"scene"`
}

type createDPoPProofParams struct {
	ResourceRequest
	Scene string `json:"scene"`
	ATH   string `json:"ath"`
}

type DPoPBinding struct {
	ClientID  string `json:"client_id"`
	KID       string `json:"kid"`
	JKT       string `json:"jkt"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

type DPoPProof struct {
	Proof     string      `json:"dpop_proof"`
	ExpiresAt int64       `json:"dpop_expires_at"`
	Binding   DPoPBinding `json:"dpop_binding"`
}

type TokenProofs struct {
	DPoPProof
	ClientAssertionToken     string `json:"asi_token"`
	ClientAssertionExpiresAt int64  `json:"asi_token_expires_at"`
}

func (c IPCClient) CreateClientAssertionAndDPoP(ctx context.Context, req TokenRequest) (*TokenProofs, error) {
	htu, err := normalizeProofRequest(req.Identity, req.HTM, req.HTU)
	if err != nil {
		return nil, err
	}
	req.HTU = htu
	if req.TokenOperation != "acquire" && !(req.CredentialType == extcred.TokenTypeUAT && req.TokenOperation == "refresh") {
		return nil, errors.New("auth-helper token_operation must be acquire or a UAT refresh")
	}
	params := createClientAssertionAndDPoPParams{TokenRequest: req, Scene: "token_request"}
	var proofs TokenProofs
	if err := c.call(ctx, "create_asi_and_dpop", params, &proofs); err != nil {
		return nil, err
	}
	if !isCompactJWS(proofs.ClientAssertionToken) || proofs.ClientAssertionExpiresAt <= 0 {
		return nil, fmt.Errorf("%w: invalid ClientAssertion token or expiry", ErrProtocol)
	}
	if err := proofs.DPoPProof.validate(req.ClientID, ""); err != nil {
		return nil, err
	}
	return &proofs, nil
}

func (c IPCClient) CreateDPoPProof(ctx context.Context, req ResourceRequest) (*DPoPProof, error) {
	htu, err := normalizeProofRequest(req.Identity, req.HTM, req.HTU)
	if err != nil {
		return nil, err
	}
	req.HTU = htu
	if req.AccessToken == "" {
		return nil, errors.New("auth-helper resource request requires an access token")
	}
	hash := sha256.Sum256([]byte(req.AccessToken))
	params := createDPoPProofParams{
		ResourceRequest: req,
		Scene:           "resource_access",
		ATH:             base64.RawURLEncoding.EncodeToString(hash[:]),
	}
	var proof DPoPProof
	if err := c.call(ctx, "create_dpop_proof", params, &proof); err != nil {
		return nil, err
	}
	if err := proof.validate(req.ClientID, req.KID); err != nil {
		return nil, err
	}
	return &proof, nil
}

func (id Identity) validate() error {
	if id.ClientID == "" || (id.CredentialType != extcred.TokenTypeUAT && id.CredentialType != extcred.TokenTypeTAT) {
		return errors.New("auth-helper requires client_id and credential_type uat or tat")
	}
	return nil
}

func normalizeProofRequest(id Identity, htm, rawHTU string) (string, error) {
	if err := id.validate(); err != nil {
		return "", err
	}
	if htm == "" {
		return "", errors.New("auth-helper requires an HTTP method")
	}
	htu, err := keysigner.NormalizeHTU(rawHTU)
	if err != nil || !strings.HasPrefix(htu, "https://") {
		return "", errors.New("auth-helper requires an absolute HTTPS request URL")
	}
	return htu, nil
}

func (p DPoPProof) validate(clientID, expectedKID string) error {
	if !isCompactJWS(p.Proof) || p.ExpiresAt <= 0 {
		return fmt.Errorf("%w: invalid DPoP proof or expiry", ErrProtocol)
	}
	if p.Binding.ClientID != clientID || p.Binding.JKT == "" || p.Binding.KID == "" ||
		p.Binding.ExpiresAt < 0 || (expectedKID != "" && p.Binding.KID != expectedKID) {
		return fmt.Errorf("%w: invalid DPoP binding", ErrProtocol)
	}
	protected, _, _ := strings.Cut(p.Proof, ".")
	headerJSON, err := base64.RawURLEncoding.DecodeString(protected)
	var header keysigner.DPoPHeader
	if err != nil || json.Unmarshal(headerJSON, &header) != nil {
		return fmt.Errorf("%w: invalid DPoP protected header", ErrProtocol)
	}
	jkt, err := header.JWK.Thumbprint()
	if err != nil || jkt != p.Binding.JKT {
		return fmt.Errorf("%w: DPoP public key does not match the returned binding", ErrProtocol)
	}
	return nil
}

func isCompactJWS(value string) bool {
	parts := strings.SplitN(value, ".", 4)
	if len(parts) != 3 || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		if _, err := base64.RawURLEncoding.DecodeString(part); err != nil {
			return false
		}
	}
	return true
}
