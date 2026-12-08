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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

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

func TestWindowsDialSupportsHardenedPipeDACLAndCallerIdentification(t *testing.T) {
	// Mirror hardened Auth-Helper pipe ACL: grant only SYNCHRONIZE |
	// FILE_READ_ATTRIBUTES | FILE_READ_DATA | FILE_WRITE_DATA (0x00100083)
	// to callers (including AppContainer tokens), deliberately omitting
	// FILE_WRITE_ATTRIBUTES and READ_CONTROL so GENERIC_READ|GENERIC_WRITE
	// fails with ERROR_ACCESS_DENIED.
	const sddl = "D:P(A;;FA;;;SY)(A;;0x00100083;;;WD)(A;;0x00100083;;;AC)"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString: %v", err)
	}
	endpoint := testPipeName(t, "lark-cli-hardened-")
	p16, err := windows.UTF16PtrFromString(endpoint)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	hPipe, err := windows.CreateNamedPipe(
		p16,
		windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1,
		4096,
		4096,
		0,
		sa,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe: %v", err)
	}
	defer windows.CloseHandle(hPipe)

	// Confirm the pipe DACL actually rejects GENERIC_READ|GENERIC_WRITE
	// (what winio.DialPipeContext requests).
	denyCtx, denyCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer denyCancel()
	if badConn, denyErr := winio.DialPipeContext(denyCtx, endpoint); denyErr == nil {
		_ = badConn.Close()
		t.Fatal("winio.DialPipeContext unexpectedly succeeded against hardened pipe DACL")
	} else if !errors.Is(denyErr, os.ErrPermission) {
		t.Fatalf("winio.DialPipeContext error = %v, want os.ErrPermission", denyErr)
	}

	advapi32 := windows.NewLazySystemDLL("advapi32.dll")
	impersonateNamedPipeClient := advapi32.NewProc("ImpersonateNamedPipeClient")
	revertToSelf := advapi32.NewProc("RevertToSelf")

	serverErr := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if err := windows.ConnectNamedPipe(hPipe, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			serverErr <- err
			return
		}
		defer windows.DisconnectNamedPipe(hPipe)

		// Read one byte so the kernel binds the client's SQOS token before impersonation.
		var b [1]byte
		var n uint32
		if err := windows.ReadFile(hPipe, b[:], &n, nil); err != nil {
			serverErr <- err
			return
		}
		r1, _, callErr := impersonateNamedPipeClient.Call(uintptr(hPipe))
		if r1 == 0 {
			serverErr <- callErr
			return
		}
		defer revertToSelf.Call()

		var tok windows.Token
		if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok); err != nil {
			serverErr <- err
			return
		}
		defer tok.Close()
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := dial(ctx, endpoint)
	if err != nil {
		t.Fatalf("dial(hardened pipe) failed: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatalf("conn.Write: %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server caller identification failed (PipeImpLevelAnonymous?): %v", err)
	}
}
