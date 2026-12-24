// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package authhelperstub

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/larksuite/cli/internal/keysigner"
	"github.com/larksuite/cli/internal/keysigner/authhelper"
	"github.com/larksuite/cli/internal/vfs"
)

type Request struct {
	Version   string            `json:"protocol_version"`
	ID        string            `json:"request_id"`
	Operation string            `json:"operation"`
	Params    map[string]string `json:"params"`
}

func Listen(t *testing.T, reply func(http.ResponseWriter, Request)) authhelper.IPCClient {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix socket, not a Windows named pipe")
	}
	dir, err := vfs.MkdirTemp("", "ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vfs.RemoveAll(dir) })
	endpoint := filepath.Join(dir, "rpc")
	listener, err := net.Listen("unix", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request Request
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
			r.Method != http.MethodPost || r.URL.Path != "/rpc" || r.Header.Get("Content-Type") != "application/json" ||
			request.ID == "" || request.Version != "1" {
			t.Errorf("invalid RPC: %s %s %+v, err=%v", r.Method, r.URL.Path, request, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(w, request)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = listener.Close() })
	return authhelper.IPCClient{Endpoint: endpoint}
}

func Result(w http.ResponseWriter, id string, result any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"protocol_version": "1", "request_id": id, "result": result})
}

func TokenProofs(t *testing.T, clientID, kid string) authhelper.TokenProofs {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, err := keysigner.PublicKeyJWK(public)
	if err != nil {
		t.Fatal(err)
	}
	jkt, err := jwk.Thumbprint()
	if err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(keysigner.DPoPHeader{Typ: "dpop+jwt", Alg: keysigner.AlgEdDSA, JWK: jwk})
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	sign := func(header []byte) string {
		input := encode(header) + "." + encode([]byte(`{}`))
		return input + "." + encode(ed25519.Sign(private, []byte(input)))
	}
	return authhelper.TokenProofs{
		DPoPProof: authhelper.DPoPProof{Proof: sign(header), ExpiresAt: 2000000000,
			Binding: authhelper.DPoPBinding{ClientID: clientID, KID: kid, JKT: jkt}},
		ClientAssertionToken: sign([]byte(`{"alg":"EdDSA"}`)), ClientAssertionExpiresAt: 2000000000,
	}
}
