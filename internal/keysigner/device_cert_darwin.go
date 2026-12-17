// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package keysigner

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"unsafe"
)

var (
	secPolicyCreateBasicX509                                func() uintptr
	secTrustCreateWithCertificates                          func(certs, policy uintptr, trust *uintptr) int32
	secTrustSetNetworkFetchAllowed                          func(trust uintptr, allow uint8) int32
	secTrustGetCertificateCount                             func(trust uintptr) int
	secTrustGetCertificateAtIndex                           func(trust uintptr, index int) uintptr
	secIdentityCreateWithCertificate                        func(keychains, certificate uintptr, identity *uintptr) int32
	secCertificateCopyData                                  func(certificate uintptr) uintptr
	secIdentityCopyPrivateKey                               func(identity uintptr, key *uintptr) int32
	kSecClassCertificate, kSecMatchLimit, kSecMatchLimitAll uintptr
)

func scanDeviceCertificates(ctx context.Context, scan *deviceCertScan) error {
	if err := loadFFI(); err != nil {
		return err
	}
	if scan.publicOnly {
		return scanKeychainCertificates(ctx, scan)
	}
	// kSecUseAuthenticationUIFail only covers the query. Suppress interaction
	// through identity lookup, private-key access and signing as well.
	err := withKeychainUserInteractionDisabled(ctx, func() error {
		return scanKeychainCertificates(ctx, scan)
	})
	if err != nil {
		scan.certs = nil
	}
	return err
}

func scanKeychainCertificates(ctx context.Context, scan *deviceCertScan) error {
	query := cfDictCreateMutable(0, 0, cbDictKey, cbDictValue)
	if query == 0 {
		return errors.New("allocate Keychain certificate query")
	}
	defer cfRelease(query)
	cfDictSetValue(query, kSecClass, kSecClassCertificate)
	cfDictSetValue(query, kSecReturnRef, kCFBooleanTrue)
	cfDictSetValue(query, kSecMatchLimit, kSecMatchLimitAll)
	cfDictSetValue(query, kSecUseAuthenticationUI, kSecUseAuthenticationUIFail)

	var certificates uintptr
	if status := secItemCopyMatching(query, &certificates); status != 0 {
		if status == -25300 { // errSecItemNotFound
			return nil
		}
		return fmt.Errorf("enumerate Keychain certificates: OSStatus %d", status)
	}
	if certificates == 0 {
		return errors.New("Keychain returned no certificate array")
	}
	defer cfRelease(certificates)
	count := cfArrayGetCount(certificates)
	for i := 0; i < count && !scan.signed(); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		cert := cfArrayGetValue(certificates, i)
		der, err := deviceCertificateDER(cert)
		if err != nil {
			scan.failures = append(scan.failures, err)
			continue
		}
		scan.consider(der, func(leaf *x509.Certificate) error {
			var identity uintptr
			if status := secIdentityCreateWithCertificate(0, cert, &identity); status != 0 {
				return fmt.Errorf("find private key for device certificate: OSStatus %d", status)
			}
			if identity == 0 {
				return errors.New("Keychain returned a null device identity")
			}
			defer cfRelease(identity)
			var key uintptr
			if status := secIdentityCopyPrivateKey(identity, &key); status != 0 {
				return fmt.Errorf("access device identity private key: OSStatus %d", status)
			}
			if key == 0 {
				return errors.New("Keychain returned a null device identity key")
			}
			defer cfRelease(key)
			return scan.proof.sign(leaf, func() ([][]byte, error) { return keychainDeviceChain(cert) }, func(alg string, input []byte) ([]byte, error) {
				if alg == AlgRS256 {
					return (rs256Algorithm{}).signKeychain(key, input)
				}
				return (es256Algorithm{}).signKeychain(key, input)
			})
		})
	}
	return nil
}

func deviceCertificateDER(cert uintptr) ([]byte, error) {
	if cert == 0 {
		return nil, errors.New("Keychain returned a null certificate")
	}
	data := secCertificateCopyData(cert)
	if data == 0 {
		return nil, errors.New("read Keychain certificate DER")
	}
	defer cfRelease(data)
	p, size := cfDataGetBytePtr(data), cfDataGetLength(data)
	if p == nil || size <= 0 {
		return nil, errors.New("Keychain returned empty certificate data")
	}
	return bytes.Clone(unsafe.Slice((*byte)(p), size)), nil
}

// Ask Security.framework for the locally available chain. The recipient owns
// tenant trust and revocation decisions; an untrusted chain can still be presented.
func keychainDeviceChain(cert uintptr) ([][]byte, error) {
	policy := secPolicyCreateBasicX509()
	if policy == 0 {
		return nil, errors.New("create Keychain X.509 policy")
	}
	defer cfRelease(policy)
	var trust uintptr
	if status := secTrustCreateWithCertificates(cert, policy, &trust); status != 0 {
		return nil, fmt.Errorf("create device certificate chain: OSStatus %d", status)
	}
	if trust == 0 {
		return nil, errors.New("Keychain returned a null certificate trust object")
	}
	defer cfRelease(trust)
	if status := secTrustSetNetworkFetchAllowed(trust, 0); status != 0 {
		return nil, fmt.Errorf("restrict device certificate chain lookup to this host: OSStatus %d", status)
	}
	count := secTrustGetCertificateCount(trust)
	chain := make([][]byte, 0, count)
	for i := 0; i < count; i++ {
		der, err := deviceCertificateDER(secTrustGetCertificateAtIndex(trust, i))
		if err != nil {
			return nil, err
		}
		chain = append(chain, der)
	}
	return chain, nil
}
