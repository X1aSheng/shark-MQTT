package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPAuth implements remote username/password authentication by POSTing JSON
// credentials to an HTTP endpoint. A 2xx response means authenticated; a
// non-2xx response is an authentication failure.
type HTTPAuth struct {
	url         string
	client      *http.Client
	headerName  string
	headerValue string
}

type httpAuthRequest struct {
	ClientID string `json:"client_id"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// NewHTTPAuth creates an HTTP authenticator. timeout <= 0 uses 5 seconds.
func NewHTTPAuth(endpoint string, timeout time.Duration) (*HTTPAuth, error) {
	u, err := url.Parse(endpoint)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.Fragment != "" ||
		(u.Scheme != "https" && u.Scheme != "http") ||
		(u.Scheme == "http" && !isLoopbackAuthHost(u.Hostname())) {
		return nil, fmt.Errorf("http auth: endpoint must use HTTPS (HTTP is allowed only on loopback)")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &HTTPAuth{
		url:    endpoint,
		client: client,
	}, nil
}

func isLoopbackAuthHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SetAuthorization adds a static Authorization header to authentication calls.
func (a *HTTPAuth) SetAuthorization(value string) {
	if a == nil {
		return
	}
	a.headerName = "Authorization"
	a.headerValue = value
}

func (a *HTTPAuth) Authenticate(ctx context.Context, clientID, username, password string) error {
	if a == nil {
		return ErrAuthFailed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := json.Marshal(httpAuthRequest{
		ClientID: clientID,
		Username: username,
		Password: password,
	})
	if err != nil {
		return fmt.Errorf("http auth: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("http auth: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if a.headerName != "" {
		req.Header.Set(a.headerName, a.headerValue)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("http auth: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return ErrAuthFailed
}
