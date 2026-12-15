// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/larksuite/cli/errs"
	"github.com/larksuite/cli/internal/dpop"
	"github.com/larksuite/cli/internal/ratelimit"
)

func TestRefreshSharesRateLimitAcrossCallers(t *testing.T) {
	setupStoredTokenTest(t)
	store, stored := newPersistedDPoPToken(t)
	stored.ExpiresAt = time.Now().Add(3 * time.Minute).UnixMilli()
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	opts := newRefreshTestOptions(stored)
	opts.DPoPKeyStore = store
	var heartbeats, requests int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == dpop.HeartbeatPath {
			heartbeats++
			return refreshHTTPResponse(req, fmt.Sprintf(`{"code":0,"data":{"now":"%d"}}`, time.Now().Unix())), nil
		}
		requests++
		r := refreshHTTPResponse(req, "rate limit exceeded")
		r.StatusCode = http.StatusTooManyRequests
		r.Header.Set("Retry-After", "120")
		return r, nil
	})}
	// Each call must read the same persisted deadline and still verify its binding.
	for range 5 {
		got, err := GetValidAccessToken(context.Background(), client, opts)
		if err != nil || got == nil || got.DPoP == nil || got.AccessToken != stored.AccessToken {
			t.Fatalf("expected existing signed access during early refresh, err = %v", err)
		}
	}
	if requests != 1 || heartbeats != 1 {
		t.Fatalf("got %d refresh attempts and %d clock syncs, want one each", requests, heartbeats)
	}
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if current == nil || current.RefreshToken != stored.RefreshToken || current.ExpiresAt != stored.ExpiresAt || current.DPoPKeyID != stored.DPoPKeyID {
		t.Fatal("rate limit changed the grant, expiry or key")
	}
}

func TestRefreshRateLimitPreservesExpiredAccessGrant(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	opts := newRefreshTestOptions(stored)
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		r := refreshHTTPResponse(req, `{"error":"invalid_grant"}`)
		r.StatusCode = http.StatusTooManyRequests
		r.Header.Set(ratelimit.HeaderReset, "90")
		r.Header.Set("Retry-After", "10")
		return r, nil
	})}
	for range 2 {
		got, err := GetValidAccessToken(context.Background(), client, opts)
		if got != nil {
			t.Fatal("returned expired access token")
		}
		requireRefreshProblem(t, err, errs.CategoryAPI, errs.SubtypeRateLimit, true)
		if delay, ok := errs.RetryAfter(err); !ok || delay < 85*time.Second || delay > 90*time.Second {
			t.Fatalf("retry delay = %s, want remaining gateway delay", delay)
		}
	}
	if requests != 1 {
		t.Fatalf("got %d token requests, want 1", requests)
	}
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if current == nil || current.RefreshToken != stored.RefreshToken {
		t.Fatal("lost refresh grant")
	}
}

func TestRefreshRateLimitRecovery(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	stored.ExpiresAt = time.Now().Add(10 * time.Second).UnixMilli()
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	opts := newRefreshTestOptions(stored)
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 3 {
			return refreshHTTPResponse(req, `{"access_token":"next","refresh_token":"rotated","expires_in":7200,"refresh_token_expires_in":86400}`), nil
		}
		r := refreshHTTPResponse(req, "")
		r.StatusCode = http.StatusTooManyRequests
		if requests == 2 {
			r.Header.Set("Retry-After", "600")
		}
		return r, nil
	})}
	for _, want := range []time.Duration{15 * time.Second, 5 * time.Minute} {
		for range 2 {
			got, err := GetValidAccessToken(context.Background(), client, opts)
			if got != nil {
				t.Fatal("returned access too close to expiry")
			}
			requireRefreshProblem(t, err, errs.CategoryAPI, errs.SubtypeRateLimit, true)
			if delay, ok := errs.RetryAfter(err); !ok || delay > want || delay < want-3*time.Second {
				t.Fatalf("delay = %s, want about %s", delay, want)
			}
		}
		current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
		if current == nil || current.RefreshToken != stored.RefreshToken {
			t.Fatal("unexpected rotation")
		}
		current.RefreshRetryAtMs = time.Now().Add(-time.Second).UnixMilli()
		if err := SetStoredToken(current); err != nil {
			t.Fatal(err)
		}
	}
	got, err := GetValidAccessToken(context.Background(), client, opts)
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if err != nil || got == nil || got.AccessToken != "next" || requests != 3 || current == nil || current.RefreshToken != "rotated" || current.RefreshRetryAtMs != 0 {
		t.Fatalf("did not resume rotation after cooldown, requests = %d, err = %v", requests, err)
	}
}

func TestRefreshRateLimitAfterAmbiguousResponse(t *testing.T) {
	setupStoredTokenTest(t)
	stored := newRefreshTestToken()
	stored.TokenType = StoredTokenTypeBearer
	stored.ExpiresAt = time.Now().Add(3 * time.Minute).UnixMilli()
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		r := refreshHTTPResponse(req, "incomplete response")
		if requests == 2 {
			r.StatusCode = http.StatusTooManyRequests
		}
		return r, nil
	})}
	got, err := GetValidAccessToken(context.Background(), client, newRefreshTestOptions(stored))
	requireRefreshProblem(t, err, errs.CategoryAPI, errs.SubtypeRateLimit, true)
	current := mustGetStoredToken(t, stored.AppId, stored.UserOpenId)
	if got != nil || requests != 2 || current == nil || *current != *stored {
		t.Fatal("ambiguous exchange reused access or changed the grant")
	}
}

func TestRefreshRateLimitAfterFailedClockSync(t *testing.T) {
	setupStoredTokenTest(t)
	store, stored := newPersistedDPoPToken(t)
	stored.ExpiresAt = time.Now().Add(3 * time.Minute).UnixMilli()
	stored.ClockSyncedAtMs = time.Now().Add(-time.Minute).UnixMilli()
	if err := SetStoredToken(stored); err != nil {
		t.Fatal(err)
	}
	opts := newRefreshTestOptions(stored)
	opts.DPoPKeyStore = store
	var heartbeats, requests int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == dpop.HeartbeatPath {
			heartbeats++
			return refreshHTTPResponse(req, "malformed"), nil
		}
		requests++
		r := refreshHTTPResponse(req, "limited")
		r.StatusCode = http.StatusTooManyRequests
		return r, nil
	})}
	for range 2 {
		got, err := GetValidAccessToken(context.Background(), client, opts)
		if got != nil {
			t.Fatal("reused a superseded clock calibration")
		}
		requireRefreshProblem(t, err, errs.CategoryAPI, errs.SubtypeRateLimit, true)
	}
	if requests != 1 || heartbeats != 2 {
		t.Fatalf("got %d refresh attempts and %d clock syncs", requests, heartbeats)
	}
}
