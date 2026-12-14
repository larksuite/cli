// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package keysigner

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func scanDeviceCertificates(ctx context.Context, scan *deviceCertScan) error {
	for _, location := range []uint32{windows.CERT_SYSTEM_STORE_CURRENT_USER, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := scanWindowsStore(ctx, location, "MY", scan); err != nil {
			scan.failures = append(scan.failures, err)
		}
		if scan.signed() {
			break
		}
	}
	if scan.publicOnly && len(scan.certs) > 1 {
		for _, location := range []uint32{windows.CERT_SYSTEM_STORE_CURRENT_USER, windows.CERT_SYSTEM_STORE_LOCAL_MACHINE} {
			if err := ctx.Err(); err != nil {
				return err
			}
			// CA stores provide optional issuer keys for OCSP ranking only;
			// missing or inaccessible CA stores degrade to Unknown rather than failing selection.
			_ = scanWindowsStore(ctx, location, "CA", scan)
		}
	}
	return nil
}

func isMissingWindowsStoreErr(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND)
}

func isEndOfWindowsStoreErr(err error) bool {
	return errors.Is(err, syscall.Errno(windows.CRYPT_E_NOT_FOUND)) || errors.Is(err, windows.ERROR_NO_MORE_FILES)
}

func scanWindowsStore(ctx context.Context, location uint32, storeName string, scan *deviceCertScan) error {
	name := windows.StringToUTF16Ptr(storeName)
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM_W, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(name)))
	runtime.KeepAlive(name)
	if isMissingWindowsStoreErr(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open Windows %s store (%#x): %w", storeName, location, err)
	}
	defer windows.CertCloseStore(store, 0)
	var cert *windows.CertContext
	for {
		// Each enumeration consumes the previous context, even at end of store.
		cert, err = windows.CertEnumCertificatesInStore(store, cert)
		if isEndOfWindowsStoreErr(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("enumerate Windows %s store (%#x): %w", storeName, location, err)
		}
		if cert == nil {
			return errors.New("Windows returned a null certificate context")
		}
		if err := ctx.Err(); err != nil {
			windows.CertFreeCertificateContext(cert)
			return err
		}
		der, err := windowsCertificateDER(cert)
		if err != nil {
			scan.failures = append(scan.failures, err)
			continue
		}
		if storeName == "CA" {
			scan.consider(der, nil)
			continue
		}
		scan.consider(der, func(leaf *x509.Certificate) error {
			var key windows.Handle
			var keySpec uint32
			var owned bool
			flags := uint32(windows.CRYPT_ACQUIRE_COMPARE_KEY_FLAG | windows.CRYPT_ACQUIRE_ONLY_NCRYPT_KEY_FLAG | windows.CRYPT_ACQUIRE_SILENT_FLAG)
			if err := windows.CryptAcquireCertificatePrivateKey(cert, flags, nil, &key, &keySpec, &owned); err != nil {
				return fmt.Errorf("access device certificate CNG private key: %w", err)
			}
			if key == 0 {
				return errors.New("Windows returned a null device certificate key")
			}
			if owned {
				defer freeCNGObject(key)
			}
			return scan.proof.sign(leaf, func() ([][]byte, error) { return windowsDeviceChain(cert) }, func(alg string, input []byte) ([]byte, error) {
				if alg == AlgRS256 {
					return (rs256Algorithm{}).signCNG(key, input)
				}
				return (es256Algorithm{}).signCNG(key, input)
			})
		})
		if scan.signed() {
			windows.CertFreeCertificateContext(cert)
			return nil
		}
	}
}

func windowsCertificateDER(cert *windows.CertContext) ([]byte, error) {
	if cert == nil || cert.EncodedCert == nil || cert.Length == 0 {
		return nil, errors.New("Windows returned empty certificate data")
	}
	return bytes.Clone(unsafe.Slice(cert.EncodedCert, cert.Length)), nil
}

func windowsDeviceChain(cert *windows.CertContext) ([][]byte, error) {
	var params windows.CertChainPara
	params.Size = uint32(unsafe.Sizeof(params))
	var ctx *windows.CertChainContext
	const cacheOnlyURLRetrieval = 0x4
	const disableAuthRootAutoUpdate = 0x100
	if err := windows.CertGetCertificateChain(0, cert, nil, cert.Store, &params, cacheOnlyURLRetrieval|disableAuthRootAutoUpdate, 0, &ctx); err != nil {
		return nil, fmt.Errorf("build local certificate chain: %w", err)
	}
	if ctx == nil {
		return nil, errors.New("Windows returned a null certificate chain")
	}
	defer windows.CertFreeCertificateChain(ctx)
	if ctx.ChainCount == 0 || ctx.Chains == nil {
		return nil, errors.New("Windows returned an empty certificate chain")
	}
	path := *ctx.Chains
	if path == nil || path.NumElements == 0 || path.Elements == nil {
		return nil, errors.New("Windows returned an empty certificate path")
	}
	chain := make([][]byte, 0, path.NumElements)
	for _, entry := range unsafe.Slice(path.Elements, path.NumElements) {
		if entry == nil {
			return nil, errors.New("Windows returned a null certificate chain entry")
		}
		der, err := windowsCertificateDER(entry.CertContext)
		if err != nil {
			return nil, err
		}
		chain = append(chain, der)
	}
	return chain, nil
}
