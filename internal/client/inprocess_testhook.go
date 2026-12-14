//go:build lantai_test_hooks

package client

import "net/http"

// NewInProcessTestClient exercises the real request paths against a synthetic
// handler, including the transfer plane, on hosts without listener privileges.
// No transport override is compiled into normal clients.
func NewInProcessTestClient(token string, transport http.RoundTripper) (*Client, error) {
	c, err := New(Config{BaseURL: "https://synthetic.invalid", SessionToken: token})
	if err != nil {
		return nil, err
	}
	c.api.Transport, c.transfer.Transport, c.recovery.Transport = transport, transport, transport
	return c, nil
}
