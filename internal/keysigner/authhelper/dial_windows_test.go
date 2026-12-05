// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

//go:build windows

package authhelper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"

	"github.com/larksuite/cli/errs"
)

func testPipeName(t *testing.T, prefix string) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return `\\.\pipe\` + prefix + hex.EncodeToString(buf[:])
}

func TestWindowsDialRejectsInvalidPipePaths(t *testing.T) {
	ctx := context.Background()
	for _, endpoint := range []string{
		"",
		`/tmp/rpc.sock`,
		`C:\pipe\helper`,
		`\\.\pipe\`,
		`\\.\pipe\sub\name`,
		`\\.\pipe\sub/name`,
		`\\server\pipe\helper`,
	} {
		t.Run(endpoint, func(t *testing.T) {
			conn, err := dial(ctx, endpoint)
			if conn != nil {
				_ = conn.Close()
			}
			if err == nil {
				t.Fatalf("dial(%q) succeeded, want error", endpoint)
			}
			var opErr *net.OpError
			if errors.As(err, &opErr) {
				t.Fatalf("invalid endpoint %q must not return *net.OpError: %v", endpoint, err)
			}
			hbErr := (IPCClient{Endpoint: endpoint, ConnectTimeout: 200 * time.Millisecond}).Heartbeat(ctx)
			if errors.Is(hbErr, ErrEndpointUnavailable) {
				t.Fatalf("invalid endpoint %q must not be classified as ErrEndpointUnavailable: %v", endpoint, hbErr)
			}
		})
	}
}

func TestWindowsDialWrapsPipeErrorsAsNetOpError(t *testing.T) {
	t.Run("missing_pipe", func(t *testing.T) {
		endpoint := testPipeName(t, "lark-cli-missing-")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		conn, err := dial(ctx, endpoint)
		if conn != nil {
			_ = conn.Close()
		}
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "dial" || opErr.Net != "pipe" {
			t.Fatalf("dial(missing) = %T (%v), want *net.OpError{Op: dial, Net: pipe}", err, err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dial(missing) lost os.ErrNotExist cause: %v", err)
		}

		hbErr := (IPCClient{Endpoint: endpoint, ConnectTimeout: 200 * time.Millisecond}).Heartbeat(ctx)
		if !errors.Is(hbErr, ErrEndpointUnavailable) {
			t.Fatalf("Heartbeat(missing) = %v, want ErrEndpointUnavailable", hbErr)
		}
		if problem, ok := errs.ProblemOf(hbErr); !ok || !strings.Contains(problem.Hint, "outside the sandbox") {
			t.Fatalf("Heartbeat(missing) problem = %+v, want sandbox retry hint", problem)
		}
	})

	t.Run("connect_timeout", func(t *testing.T) {
		endpoint := testPipeName(t, "lark-cli-busy-")
		// A listening pipe with no Accept loop leaves its handle unaccepted,
		// causing DialPipeContext to wait until connectTimeout expires.
		ln, err := winio.ListenPipe(endpoint, &winio.PipeConfig{
			InputBufferSize:  4096,
			OutputBufferSize: 4096,
		})
		if err != nil {
			t.Fatalf("ListenPipe: %v", err)
		}
		defer ln.Close()

		dialCtx, dialCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer dialCancel()
		conn, err := dial(dialCtx, endpoint)
		if conn != nil {
			_ = conn.Close()
		}
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "dial" || opErr.Net != "pipe" {
			t.Fatalf("dial(timeout) = %T (%v), want *net.OpError{Op: dial, Net: pipe}", err, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("dial(timeout) lost context.DeadlineExceeded cause: %v", err)
		}

		hbErr := (IPCClient{Endpoint: endpoint, ConnectTimeout: 150 * time.Millisecond, RequestTimeout: time.Second}).Heartbeat(context.Background())
		if !errors.Is(hbErr, ErrEndpointUnavailable) {
			t.Fatalf("Heartbeat(timeout) = %v, want ErrEndpointUnavailable", hbErr)
		}
		if problem, ok := errs.ProblemOf(hbErr); !ok || !strings.Contains(problem.Hint, "outside the sandbox") {
			t.Fatalf("Heartbeat(timeout) problem = %+v, want sandbox retry hint", problem)
		}
	})

	t.Run("access_denied", func(t *testing.T) {
		endpoint := testPipeName(t, "lark-cli-denied-")
		ln, err := winio.ListenPipe(endpoint, &winio.PipeConfig{
			SecurityDescriptor: "D:P(A;;GA;;;SY)",
			InputBufferSize:    4096,
			OutputBufferSize:   4096,
		})
		if err != nil {
			t.Skipf("cannot create SYSTEM-only ACL pipe in this environment: %v", err)
		}
		defer ln.Close()

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, err := dial(ctx, endpoint)
		if conn != nil {
			_ = conn.Close()
		}
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "dial" || opErr.Net != "pipe" {
			t.Fatalf("dial(denied) = %T (%v), want *net.OpError{Op: dial, Net: pipe}", err, err)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("dial(denied) lost os.ErrPermission cause: %v", err)
		}

		hbErr := (IPCClient{Endpoint: endpoint, ConnectTimeout: 200 * time.Millisecond}).Heartbeat(ctx)
		if !errors.Is(hbErr, ErrEndpointUnavailable) {
			t.Fatalf("Heartbeat(denied) = %v, want ErrEndpointUnavailable", hbErr)
		}
		if problem, ok := errs.ProblemOf(hbErr); !ok || !strings.Contains(problem.Hint, "outside the sandbox") {
			t.Fatalf("Heartbeat(denied) problem = %+v, want sandbox retry hint", problem)
		}
	})
}

func TestWindowsNamedPipeHeartbeatAndBusinessError(t *testing.T) {
	endpoint := testPipeName(t, "lark-cli-ok-")
	ln, err := winio.ListenPipe(endpoint, &winio.PipeConfig{
		InputBufferSize:  65536,
		OutputBufferSize: 65536,
	})
	if err != nil {
		t.Fatalf("ListenPipe: %v", err)
	}
	defer ln.Close()

	var returnBizErr atomic.Bool
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				RequestID string `json:"request_id"`
				Operation string `json:"operation"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Connection", "close")
			if returnBizErr.Load() {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"request_id": req.RequestID,
					"error": map[string]any{
						"code":   "identity_untrusted",
						"stage":  "agent_identification",
						"reason": "identity_evidence_invalid",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id": req.RequestID,
				"result":     map[string]any{"status": "running"},
			})
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := IPCClient{Endpoint: endpoint, ConnectTimeout: time.Second, RequestTimeout: 2 * time.Second}
	if err := client.Heartbeat(context.Background()); err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}

	returnBizErr.Store(true)
	bizErr := client.Heartbeat(context.Background())
	if errors.Is(bizErr, ErrEndpointUnavailable) {
		t.Fatalf("business error must not be ErrEndpointUnavailable: %v", bizErr)
	}
	problem, ok := errs.ProblemOf(bizErr)
	if !ok || problem.Hint != "" || !strings.Contains(problem.Message, "identity_untrusted (stage=agent_identification, reason=identity_evidence_invalid)") {
		t.Fatalf("business error problem = %+v", problem)
	}
}
