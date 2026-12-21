package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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
func NewHTTPAuth(url string, timeout time.Duration) (*HTTPAuth, error) {
	if url == "" {
		return nil, fmt.Errorf("http auth: URL is required")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &HTTPAuth{
		url:    url,
		client: &http.Client{Timeout: timeout},
	}, nil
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
