// Package odoorpc is the small Odoo client the rclone backend needs. It speaks
// Odoo's /jsonrpc endpoint (Odoo 18 and 19) and the Odoo 19 /json/2 API, both
// authenticated with an API key, and implements only the model methods the
// backend calls.
package odoorpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Protocol selects the Odoo endpoint.
type Protocol string

const (
	// JSONRPC is Odoo's /jsonrpc endpoint with an API key as the password.
	JSONRPC Protocol = "jsonrpc"
	// JSON2 is Odoo 19's /json/2 API with an API key as a bearer token.
	JSON2 Protocol = "json2"
)

// Config holds connection settings. APIKey is a secret: it is sent only to URL's
// origin and never appears in errors.
type Config struct {
	URL         string
	Protocol    Protocol
	Database    string // required for JSONRPC; optional X-Odoo-Database for JSON2
	User        string // login, required for JSONRPC
	APIKey      string
	MaxResponse int64 // largest accepted response body in bytes
}

// Client calls Odoo model methods as the API key's user.
type Client struct {
	cfg  Config
	base string
	http *http.Client

	mu  sync.Mutex
	uid int64 // JSONRPC user id, resolved on first call
}

// New validates cfg and returns a client. URLs must be https, except http on a
// loopback host for local development; userinfo, queries and fragments are refused.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		return nil, errors.New("odoo: url must be an absolute http(s) URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("odoo: url must not contain credentials, a query or a fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, errors.New("odoo: url must use https (http is allowed only for loopback hosts)")
		}
	default:
		return nil, errors.New("odoo: url must use https")
	}
	switch cfg.Protocol {
	case JSONRPC:
		if cfg.Database == "" || cfg.User == "" {
			return nil, errors.New("odoo: the jsonrpc protocol needs database and user")
		}
	case JSON2:
	default:
		return nil, fmt.Errorf("odoo: unknown protocol %q (use jsonrpc or json2)", cfg.Protocol)
	}
	if cfg.APIKey == "" {
		return nil, errors.New("odoo: api_key is required")
	}
	if cfg.MaxResponse <= 0 {
		return nil, errors.New("odoo: response limit must be positive")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if u.Scheme == "http" {
		// Plain http stays on this machine: no proxy, and only loopback addresses.
		transport.Proxy = nil
		dialer := &net.Dialer{Timeout: 30 * time.Second, Control: requireLoopback}
		transport.DialContext = dialer.DialContext
	}
	return &Client{
		cfg:  cfg,
		base: strings.TrimSuffix(u.String(), "/"),
		http: &http.Client{
			Transport: transport,
			// Never follow redirects: the key must not reach another location.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func requireLoopback(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return errors.New("odoo: http is allowed only for loopback addresses")
	}
	return nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Identity names the server, database and user this client acts as, so callers
// can tell whether two clients reach the same data with the same rights.
func (c *Client) Identity() string {
	return strings.Join([]string{string(c.cfg.Protocol), c.base, c.cfg.Database, c.cfg.User, c.cfg.APIKey}, "\x00")
}

// SearchRead returns the fields of records matching domain, decoded into out.
func (c *Client) SearchRead(ctx context.Context, model string, domain []any, fields []string, limit int, order string, out any) error {
	kw := map[string]any{"fields": fields}
	if limit > 0 {
		kw["limit"] = limit
	}
	if order != "" {
		kw["order"] = order
	}
	return c.call(ctx, model, "search_read", []any{domain}, "domain", domain, kw, out)
}

// Read returns the fields of the given records the user can see, decoded into out.
func (c *Client) Read(ctx context.Context, model string, ids []int64, fields []string, out any) error {
	return c.call(ctx, model, "read", []any{ids}, "ids", ids, map[string]any{"fields": fields}, out)
}

// AvailableModels returns the technical names of the models the user can read,
// without abstract and transient ones. Unlike reading ir.model, any internal
// user may call it; for other users Odoo returns none.
// atlas: base/available-models-internal-user
func (c *Client) AvailableModels(ctx context.Context) ([]string, error) {
	var models []struct {
		Model string `json:"model"`
	}
	if err := c.call(ctx, "ir.model", "get_available_models", nil, "", nil, map[string]any{}, &models); err != nil {
		return nil, err
	}
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Model
	}
	return names, nil
}

// FieldsGet describes the given fields of model, decoded into out. Fields the
// model lacks or the user can't access are left out of the result.
func (c *Client) FieldsGet(ctx context.Context, model string, fields, attributes []string, out any) error {
	kw := map[string]any{"allfields": fields, "attributes": attributes}
	return c.call(ctx, model, "fields_get", nil, "", nil, kw, out)
}

// SearchCount counts records matching domain.
func (c *Client) SearchCount(ctx context.Context, model string, domain []any) (int64, error) {
	var n int64
	err := c.call(ctx, model, "search_count", []any{domain}, "domain", domain, map[string]any{}, &n)
	return n, err
}

// Create creates one record and returns its id.
func (c *Client) Create(ctx context.Context, model string, vals map[string]any, context map[string]any) (int64, error) {
	kw := withContext(map[string]any{}, context)
	if c.cfg.Protocol == JSON2 {
		var ids []int64
		if err := c.call(ctx, model, "create", nil, "vals_list", []any{vals}, kw, &ids); err != nil {
			return 0, err
		}
		if len(ids) != 1 {
			return 0, &Error{Kind: Other, Message: "create returned no record"}
		}
		return ids[0], nil
	}
	var id int64
	err := c.call(ctx, model, "create", []any{vals}, "", nil, kw, &id)
	return id, err
}

// Write updates the given records.
func (c *Client) Write(ctx context.Context, model string, ids []int64, vals map[string]any, context map[string]any) error {
	kw := withContext(map[string]any{}, context)
	if c.cfg.Protocol == JSON2 {
		kw["vals"] = vals
	}
	return c.mutate(ctx, model, "write", []any{ids, vals}, ids, kw)
}

// Unlink deletes the given records.
func (c *Client) Unlink(ctx context.Context, model string, ids []int64) error {
	return c.mutate(ctx, model, "unlink", []any{ids}, ids, map[string]any{})
}

// mutate calls write or unlink, which return true on success.
func (c *Client) mutate(ctx context.Context, model, method string, args []any, ids []int64, kw map[string]any) error {
	var ok bool
	if err := c.call(ctx, model, method, args, "ids", ids, kw, &ok); err != nil {
		return err
	}
	if !ok {
		return &Error{Kind: Other, Message: method + " did not succeed"}
	}
	return nil
}

func withContext(kw map[string]any, context map[string]any) map[string]any {
	if len(context) > 0 {
		kw["context"] = context
	}
	return kw
}

// call sends one model method. JSONRPC passes args positionally; JSON2 passes
// the first argument under name (when set) alongside kw.
func (c *Client) call(ctx context.Context, model, method string, args []any, name string, first any, kw map[string]any, out any) error {
	return c.redact(c.send(ctx, model, method, args, name, first, kw, out))
}

// redact removes the API key from an error's text, in case the server or a
// proxy echoed it. Error kinds and wrapped causes (such as cancellation) are kept.
func (c *Client) redact(err error) error {
	if err == nil || !strings.Contains(err.Error(), c.cfg.APIKey) {
		return err
	}
	clean := func(s string) string { return strings.ReplaceAll(s, c.cfg.APIKey, "<redacted>") }
	var e *Error
	if errors.As(err, &e) {
		return &Error{Kind: e.Kind, Message: clean(e.Message)}
	}
	return &redactedError{msg: clean(err.Error()), err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }

// Is matches the original error's causes without exposing its text.
func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }

func (c *Client) send(ctx context.Context, model, method string, args []any, name string, first any, kw map[string]any, out any) error {
	if c.cfg.Protocol == JSON2 {
		body := make(map[string]any, len(kw)+1)
		for k, v := range kw {
			body[k] = v
		}
		if name != "" {
			body[name] = first
		}
		return c.json2(ctx, model, method, body, out)
	}
	uid, err := c.authenticate(ctx)
	if err != nil {
		return err
	}
	if args == nil {
		args = []any{}
	}
	return c.jsonrpc(ctx, "object", "execute_kw",
		[]any{c.cfg.Database, uid, c.cfg.APIKey, model, method, args, kw}, out)
}

func (c *Client) authenticate(ctx context.Context) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uid != 0 {
		return c.uid, nil
	}
	var raw json.RawMessage
	if err := c.jsonrpc(ctx, "common", "authenticate",
		[]any{c.cfg.Database, c.cfg.User, c.cfg.APIKey, map[string]any{}}, &raw); err != nil {
		return 0, err
	}
	var uid int64
	if err := json.Unmarshal(raw, &uid); err != nil || uid <= 0 {
		return 0, &Error{Kind: Auth, Message: "authentication failed"}
	}
	c.uid = uid
	return uid, nil
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Name    string `json:"name"`
		Message string `json:"message"`
	} `json:"data"`
}

func (c *Client) jsonrpc(ctx context.Context, service, method string, args []any, out any) error {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "call",
		"id":      1,
		"params":  map[string]any{"service": service, "method": method, "args": args},
	}
	status, body, err := c.post(ctx, c.base+"/jsonrpc", payload, nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return statusError(status, "", "")
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcError       `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return &Error{Kind: Other, Message: "invalid JSON-RPC response"}
	}
	if resp.Error != nil {
		msg := resp.Error.Data.Message
		if msg == "" {
			msg = resp.Error.Message
		}
		return &Error{Kind: kindOf(resp.Error.Data.Name), Message: msg}
	}
	return decode(resp.Result, out)
}

func (c *Client) json2(ctx context.Context, model, method string, body map[string]any, out any) error {
	headers := map[string]string{"Authorization": "bearer " + c.cfg.APIKey}
	if c.cfg.Database != "" {
		headers["X-Odoo-Database"] = c.cfg.Database
	}
	status, resp, err := c.post(ctx, c.base+"/json/2/"+url.PathEscape(model)+"/"+url.PathEscape(method), body, headers)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var e struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(resp, &e)
		return statusError(status, e.Name, e.Message)
	}
	return decode(resp, out)
}

func decode(raw json.RawMessage, out any) error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &Error{Kind: Other, Message: "unexpected result shape"}
	}
	return nil
}

func (c *Client) post(ctx context.Context, endpoint string, payload any, headers map[string]string) (int, []byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "godoo-rclone")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// net/http errors name the URL, never headers or bodies.
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxResponse+1))
	if err != nil {
		return 0, nil, err
	}
	if int64(len(body)) > c.cfg.MaxResponse {
		return 0, nil, &Error{Kind: TooLarge, Message: "Odoo response exceeds the size limit"}
	}
	return resp.StatusCode, body, nil
}
