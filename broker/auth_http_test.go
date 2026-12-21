package broker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPAuthAuthenticate(t *testing.T) {
	var got httpAuthRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}

		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if got.Username == "deny" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	auth, err := NewHTTPAuth(server.URL, time.Second)
	if err != nil {
		t.Fatalf("NewHTTPAuth: %v", err)
	}
	auth.SetAuthorization("Bearer secret")

	if err := auth.Authenticate(context.Background(), "client-1", "allow", "pw"); err != nil {
		t.Fatalf("allow authenticate: %v", err)
	}
	if got.ClientID != "client-1" || got.Username != "allow" || got.Password != "pw" {
		t.Errorf("request = %+v", got)
	}
	if err := auth.Authenticate(context.Background(), "client-2", "deny", "pw"); err != ErrAuthFailed {
		t.Errorf("deny authenticate = %v, want ErrAuthFailed", err)
	}
}

func TestHTTPAuthRejectsInsecureEndpointAndRedirect(t *testing.T) {
	if _, err := NewHTTPAuth("http://auth.example.com/check", time.Second); err == nil {
		t.Fatal("remote HTTP endpoint accepted")
	}

	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	auth, err := NewHTTPAuth(source.URL, time.Second)
	if err != nil {
		t.Fatalf("NewHTTPAuth: %v", err)
	}
	if err := auth.Authenticate(context.Background(), "client", "user", "secret"); err != ErrAuthFailed {
		t.Errorf("redirect authentication = %v, want ErrAuthFailed", err)
	}
	if redirected.Load() {
		t.Error("authentication request followed redirect and forwarded credentials")
	}
}
