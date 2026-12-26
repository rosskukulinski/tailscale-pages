// Package tsapi is the small part of the Tailscale API tspages needs:
// deleting a device, authenticated as an OAuth client or with an API key.
package tsapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultBaseURL is the Tailscale API.
const DefaultBaseURL = "https://api.tailscale.com"

// scope is the one OAuth scope deleting a device needs. Tokens are requested
// with only this scope, even if the client holds more.
const scope = "devices:core"

// ErrNotFound means the API knows no such device: it is already gone, or
// the OAuth client belongs to another tailnet.
var ErrNotFound = errors.New("device not found")

// StatusError is a response the API gave other than 200.
type StatusError struct {
	Op      string // what was attempted
	Code    int
	Message string // the API's explanation, if it gave one
}

func (e *StatusError) Error() string {
	s := fmt.Sprintf("%s: HTTP %d", e.Op, e.Code)
	if e.Message != "" {
		s += fmt.Sprintf(" (%q)", e.Message)
	}
	return s
}

// Rejected reports whether err is the API turning the request down, rather
// than being unreachable, overloaded or broken.
func Rejected(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code >= 400 && se.Code < 500 &&
		se.Code != http.StatusRequestTimeout && se.Code != http.StatusTooManyRequests
}

// Client calls the API as an OAuth client, or with an API access token.
type Client struct {
	baseURL, id, secret string
	apiKey              string // used as is when set; id and secret are then empty
	http                *http.Client
}

// New returns a Client for the OAuth client id with the given secret.
func New(baseURL, id, secret string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		id:      id,
		secret:  secret,
		http: &http.Client{
			Timeout: 10 * time.Second,
			// The API doesn't redirect. Don't carry the secret elsewhere
			// if something in between does.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// NewWithAPIKey returns a Client that authenticates with an API access
// token (tskey-api-...), as a person's own credential would.
func NewWithAPIKey(baseURL, key string) *Client {
	c := New(baseURL, "", "")
	c.apiKey = key
	return c
}

// Check verifies that the API issues the client a token that can delete
// devices.
func (c *Client) Check(ctx context.Context) error {
	_, err := c.token(ctx)
	return err
}

// DeleteDevice removes the device with the given node ID (tailcfg's
// StableNodeID, the API's nodeId) from the tailnet.
func (c *Client) DeleteDevice(ctx context.Context, nodeID string) error {
	if nodeID == "" {
		return errors.New("no device ID")
	}
	// Tokens last an hour and deletes are rare, so each gets its own.
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+"/api/v2/device/"+url.PathEscape(nodeID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	_, err = c.do(req, "deleting the device")
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return ErrNotFound
	}
	return err
}

func (c *Client) token(ctx context.Context) (string, error) {
	if c.apiKey != "" {
		return c.apiKey, nil
	}
	const op = "getting an OAuth token with the " + scope + " scope"
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.id},
		"client_secret": {c.secret},
		"scope":         {scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v2/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body, err := c.do(req, op)
	if err != nil {
		return "", err
	}
	var res struct {
		AccessToken string `json:"access_token"`
	}
	// Don't wrap the decoding error: it could quote part of the token.
	if json.Unmarshal(body, &res) != nil || res.AccessToken == "" {
		return "", fmt.Errorf("%s: the response has no access_token", op)
	}
	return res.AccessToken, nil
}

// do sends req and returns the body of a 200 response.
func (c *Client) do(req *http.Request, op string) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &e)
		return nil, &StatusError{Op: op, Code: resp.StatusCode, Message: e.Message}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return body, nil
}
