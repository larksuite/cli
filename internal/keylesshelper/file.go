// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keylesshelper

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/auth/jwt"
	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/validate"
	"github.com/larksuite/cli/internal/vfs"
)

const (
	maxPrivateKeyFileBytes = 1_048_576
	FileSignerName         = "file"

	privateKeyAccessHint   = "check the private key path and read permissions; if sandbox restrictions block file access, retry outside the sandbox"
	privateKeyPathHint     = "check that the private key path is valid and outside protected directories"
	privateKeyRegularHint  = "check that the path points to a non-empty regular private key file no larger than 1 MiB"
	privateKeyMaterialHint = "check that the file contains one supported PEM private key"
)

var ErrLifecycleNotSupported = errors.New("signing key lifecycle operation is unsupported")

func isPrivateKeyAccessError(err error) bool {
	var pathErr *fs.PathError
	return errors.As(err, &pathErr) || errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)
}

// PrivateKeyPathHint classifies path-resolution errors into filesystem access
// or path policy guidance.
func PrivateKeyPathHint(err error) string {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	if isPrivateKeyAccessError(err) {
		return privateKeyAccessHint
	}
	return privateKeyPathHint
}

// PrivateKeyFileHint returns recovery guidance for a FileSigner error,
// preferring the hint attached when the error was classified.
func PrivateKeyFileHint(err error) string {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	if p, ok := errs.ProblemOf(err); ok && p.Hint != "" {
		return p.Hint
	}
	if isPrivateKeyAccessError(err) {
		return privateKeyAccessHint
	}
	return privateKeyMaterialHint
}

// FileSigner reads a host-local credential referenced by keysigner.KeyRef.Label
// through vfs. It is independent of workspace FileIO and never copies the key.
type FileSigner struct {
	// Set only on the private copy used to sign a single assertion.
	key crypto.Signer
}

func (s *FileSigner) load(ctx context.Context, ref keysigner.KeyRef) (crypto.Signer, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if ref.Label == "" {
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "keysigner: private key file path is empty").
			WithHint("%s", privateKeyPathHint)
	}
	if s.key != nil {
		return s.key, nil
	}
	data, hint, err := readPrivateKeyData(ref.Label)
	if err != nil {
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "cannot read private key file: %v", err).
			WithCause(err).WithHint("%s", hint)
	}
	key, err := parsePrivateKey(data)
	if err != nil {
		return nil, errs.NewConfigError(errs.SubtypeInvalidConfig, "invalid private key file: %v", err).
			WithCause(err).WithHint("%s", privateKeyMaterialHint)
	}
	return key, nil
}

// SignClientAssertion reads the PEM once so a rotation cannot separate the
// public key used for kid from the private key used for the signature.
func (s *FileSigner) SignClientAssertion(ctx context.Context, ref keysigner.KeyRef, clientID, audience string, now time.Time) (string, error) {
	key, err := s.load(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("jwt: public key: %w", err)
	}
	return jwt.SignClientAssertion(ctx, &FileSigner{key: key}, ref, clientID, audience, now)
}

func (s *FileSigner) EnsureKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	return s.PublicKey(ctx, ref)
}

func (*FileSigner) Name() string { return FileSignerName }

func (*FileSigner) SecurityLevel() keysigner.SecurityLevel { return keysigner.SecurityLevelL3 }

func (s *FileSigner) PublicKey(ctx context.Context, ref keysigner.KeyRef) (crypto.PublicKey, error) {
	key, err := s.load(ctx, ref)
	if err != nil {
		return nil, err
	}
	public := key.Public()
	if err := validateRequestedAlgorithm(ref, public); err != nil {
		return nil, err
	}
	return public, nil
}

func (s *FileSigner) Sign(ctx context.Context, ref keysigner.KeyRef, signingInput []byte) ([]byte, string, error) {
	key, err := s.load(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	if err := validateRequestedAlgorithm(ref, key.Public()); err != nil {
		return nil, "", err
	}
	signature, algorithm, err := keysigner.SignWithPrivateKey(key, signingInput)
	if err != nil {
		keyType := "Ed25519"
		switch key.(type) {
		case *rsa.PrivateKey:
			keyType = "RSA"
		case *ecdsa.PrivateKey:
			keyType = "EC"
		}
		return nil, "", fmt.Errorf("keysigner: sign with %s private key file: %w", keyType, err)
	}
	return signature, algorithm, nil
}

func (s *FileSigner) DeleteKey(ctx context.Context, ref keysigner.KeyRef) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if ref.Label == "" {
		return fmt.Errorf("keysigner: private key file path is empty")
	}
	return ErrLifecycleNotSupported
}

func validateRequestedAlgorithm(ref keysigner.KeyRef, public crypto.PublicKey) error {
	if ref.Algorithm == "" {
		return nil
	}
	algorithm, err := keysigner.AlgForKey(public)
	if err != nil {
		return err
	}
	if ref.Algorithm != algorithm {
		return fmt.Errorf("%w: requested %s for %s key", keysigner.ErrUnsupportedAlgorithm, ref.Algorithm, algorithm)
	}
	return nil
}

// ResolvePrivateKeyFilePath validates a local credential path and resolves it
// before persistence so changing the working directory cannot change the key.
func ResolvePrivateKeyFilePath(path string) (string, error) {
	if _, err := validate.LocalInputPath(path); err != nil {
		return "", err
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		dir, err := vfs.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/"))
	}
	if !filepath.IsAbs(path) {
		if filepath.VolumeName(path) != "" {
			return "", fmt.Errorf("private key path must not be drive-relative")
		}
		dir, err := vfs.Getwd()
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, path)
	}
	resolved, err := vfs.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return validate.LocalInputPath(resolved)
}

func readPrivateKeyData(path string) ([]byte, string, error) {
	path, err := ResolvePrivateKeyFilePath(path)
	if err != nil {
		return nil, PrivateKeyPathHint(err), fmt.Errorf("keysigner: resolve private key file: %w", err)
	}
	info, err := vfs.Stat(path)
	if err != nil {
		return nil, privateKeyAccessHint, fmt.Errorf("keysigner: stat private key file: %w", err)
	}
	if err := validatePrivateKeyFileInfo(info.Size(), info.Mode()); err != nil {
		return nil, privateKeyRegularHint, err
	}
	f, err := vfs.OpenFile(path, privateKeyOpenFlags, 0)
	if err != nil {
		return nil, privateKeyAccessHint, fmt.Errorf("keysigner: open private key file: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, privateKeyAccessHint, fmt.Errorf("keysigner: stat opened private key file: %w", err)
	}
	if err := validatePrivateKeyFileInfo(opened.Size(), opened.Mode()); err != nil {
		return nil, privateKeyRegularHint, err
	}
	return readBoundedPrivateKey(f)
}

func validatePrivateKeyFileInfo(size int64, mode fs.FileMode) error {
	if !mode.IsRegular() || size <= 0 || size > maxPrivateKeyFileBytes {
		return fmt.Errorf("keysigner: private key file must be a non-empty regular file no larger than %d bytes", maxPrivateKeyFileBytes)
	}
	return nil
}

func readBoundedPrivateKey(r io.Reader) ([]byte, string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxPrivateKeyFileBytes+1))
	if err != nil {
		return nil, privateKeyAccessHint, fmt.Errorf("keysigner: read private key file: %w", err)
	}
	if len(data) > maxPrivateKeyFileBytes {
		return nil, privateKeyRegularHint, fmt.Errorf("keysigner: private key file exceeds %d bytes", maxPrivateKeyFileBytes)
	}
	return data, "", nil
}

func parsePrivateKey(data []byte) (crypto.Signer, error) {
	block, rest := pem.Decode(data)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("keysigner: private key file must contain exactly one PEM block")
	}

	var (
		parsed any
		err    error
	)
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		parsed, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("keysigner: unsupported PEM block type %q", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("keysigner: parse private key file: %w", err)
	}
	key, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("keysigner: parsed private key type %T cannot sign", parsed)
	}
	if rsaKey, ok := key.(*rsa.PrivateKey); ok && rsaKey.N.BitLen() < 2048 {
		return nil, fmt.Errorf("keysigner: RSA private key must be at least 2048 bits")
	}
	if _, err := keysigner.AlgForKey(key.Public()); err != nil {
		return nil, err
	}
	return key, nil
}
