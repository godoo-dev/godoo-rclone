package odoorpc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNewValidatesURL(t *testing.T) {
	base := Config{Protocol: JSON2, APIKey: "k", MaxResponse: 1 << 20}
	for raw, ok := range map[string]bool{
		"https://odoo.example.com":         true,
		"https://odoo.example.com/":        true,
		"http://127.0.0.1:8069":            true,
		"http://localhost:8069":            true,
		"http://[::1]:8069":                true,
		"http://odoo.example.com":          false,
		"https://user:pw@odoo.example.com": false,
		"https://odoo.example.com/?db=x":   false,
		"https://odoo.example.com/#x":      false,
		"ftp://odoo.example.com":           false,
		"odoo.example.com":                 false,
	} {
		cfg := base
		cfg.URL = raw
		if _, err := New(cfg); (err == nil) != ok {
			t.Errorf("%s: err=%v, want ok=%v", raw, err, ok)
		}
	}
	if _, err := New(Config{URL: "https://x.example", Protocol: JSONRPC, APIKey: "k", MaxResponse: 1}); err == nil {
		t.Error("jsonrpc without database and user accepted")
	}
}

type recorded struct {
	path    string
	headers http.Header
	body    map[string]any
}

func server(t *testing.T, handler func(r recorded) (int, string)) (*httptest.Server, *[]recorded) {
	t.Helper()
	var calls []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec := recorded{path: r.URL.Path, headers: r.Header.Clone()}
		_ = json.Unmarshal(raw, &rec.body)
		calls = append(calls, rec)
		status, body := handler(rec)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestJSONRPCWire(t *testing.T) {
	srv, calls := server(t, func(r recorded) (int, string) {
		params := r.body["params"].(map[string]any)
		if params["method"] == "authenticate" {
			return 200, `{"jsonrpc":"2.0","id":1,"result":7}`
		}
		args := params["args"].([]any)
		switch args[4] {
		case "create":
			return 200, `{"jsonrpc":"2.0","id":1,"result":42}`
		case "search_count":
			return 200, `{"jsonrpc":"2.0","id":1,"result":3}`
		case "get_available_models":
			return 200, `{"jsonrpc":"2.0","id":1,"result":[{"model":"res.partner","display_name":"Contact"}]}`
		case "fields_get":
			return 200, `{"jsonrpc":"2.0","id":1,"result":{}}`
		}
		return 200, `{"jsonrpc":"2.0","id":1,"result":true}`
	})
	c, err := New(Config{URL: srv.URL, Protocol: JSONRPC, Database: "db", User: "u", APIKey: "secret", MaxResponse: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := c.Create(ctx, "ir.attachment", map[string]any{"name": "a"}, map[string]any{"image_no_postprocess": true})
	if err != nil || id != 42 {
		t.Fatalf("create: %d %v", id, err)
	}
	if n, err := c.SearchCount(ctx, "res.partner", []any{[]any{"id", "=", 1}}); err != nil || n != 3 {
		t.Fatalf("search_count: %d %v", n, err)
	}
	if err := c.Write(ctx, "ir.attachment", []int64{5}, map[string]any{"name": "b"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Unlink(ctx, "ir.attachment", []int64{5}); err != nil {
		t.Fatal(err)
	}
	checkIntrospection(ctx, t, c)
	if len(*calls) != 7 {
		t.Fatalf("%d calls, want authenticate once plus 6", len(*calls))
	}
	auth := (*calls)[0].body["params"].(map[string]any)
	if got, _ := json.Marshal(auth["args"]); string(got) != `["db","u","secret",{}]` {
		t.Errorf("authenticate args %s", got)
	}
	want := []string{
		`["db",7,"secret","ir.attachment","create",[{"name":"a"}],{"context":{"image_no_postprocess":true}}]`,
		`["db",7,"secret","res.partner","search_count",[[["id","=",1]]],{}]`,
		`["db",7,"secret","ir.attachment","write",[[5],{"name":"b"}],{}]`,
		`["db",7,"secret","ir.attachment","unlink",[[5]],{}]`,
		`["db",7,"secret","ir.model","get_available_models",[],{}]`,
		`["db",7,"secret","res.partner","fields_get",[],{"allfields":["message_ids"],"attributes":["related"]}]`,
	}
	for i, w := range want {
		call := (*calls)[i+1]
		params := call.body["params"].(map[string]any)
		got, _ := json.Marshal(params["args"])
		if call.path != "/jsonrpc" || params["service"] != "object" || params["method"] != "execute_kw" || string(got) != w {
			t.Errorf("call %d: %s %v %s, want %s", i, call.path, params["method"], got, w)
		}
	}
}

func checkIntrospection(ctx context.Context, t *testing.T, c *Client) {
	t.Helper()
	if models, err := c.AvailableModels(ctx); err != nil || len(models) != 1 || models[0] != "res.partner" {
		t.Fatalf("available models: %v %v", models, err)
	}
	var fields map[string]any
	if err := c.FieldsGet(ctx, "res.partner", []string{"message_ids"}, []string{"related"}, &fields); err != nil || fields == nil {
		t.Fatalf("fields_get: %v %v", fields, err)
	}
}

func TestJSON2Wire(t *testing.T) {
	srv, calls := server(t, func(r recorded) (int, string) {
		switch {
		case strings.HasSuffix(r.path, "/create"):
			return 200, `[42]`
		case strings.HasSuffix(r.path, "/search_read"):
			return 200, `[{"id":1}]`
		case strings.HasSuffix(r.path, "/get_available_models"):
			return 200, `[{"model":"res.partner","display_name":"Contact"}]`
		case strings.HasSuffix(r.path, "/fields_get"):
			return 200, `{}`
		}
		return 200, `true`
	})
	c, err := New(Config{URL: srv.URL + "/", Protocol: JSON2, Database: "db", APIKey: "secret", MaxResponse: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if id, err := c.Create(ctx, "ir.attachment", map[string]any{"name": "a"}, nil); err != nil || id != 42 {
		t.Fatalf("create: %d %v", id, err)
	}
	var rows []map[string]any
	if err := c.SearchRead(ctx, "res.partner", []any{}, []string{"id"}, 5, "id desc", &rows); err != nil || len(rows) != 1 {
		t.Fatalf("search_read: %v %v", rows, err)
	}
	if err := c.Write(ctx, "ir.attachment", []int64{5}, map[string]any{"name": "b"}, map[string]any{"x": true}); err != nil {
		t.Fatal(err)
	}
	checkIntrospection(ctx, t, c)
	want := []struct{ path, body string }{
		{"/json/2/ir.attachment/create", `{"vals_list":[{"name":"a"}]}`},
		{"/json/2/res.partner/search_read", `{"domain":[],"fields":["id"],"limit":5,"order":"id desc"}`},
		{"/json/2/ir.attachment/write", `{"context":{"x":true},"ids":[5],"vals":{"name":"b"}}`},
		{"/json/2/ir.model/get_available_models", `{}`},
		{"/json/2/res.partner/fields_get", `{"allfields":["message_ids"],"attributes":["related"]}`},
	}
	for i, w := range want {
		call := (*calls)[i]
		got, _ := json.Marshal(call.body)
		if call.path != w.path || string(got) != w.body {
			t.Errorf("call %d: %s %s, want %s %s", i, call.path, got, w.path, w.body)
		}
		if call.headers.Get("Authorization") != "bearer secret" || call.headers.Get("X-Odoo-Database") != "db" {
			t.Errorf("call %d headers: %v", i, call.headers)
		}
	}
}

func TestErrors(t *testing.T) {
	cases := []struct {
		protocol Protocol
		status   int
		body     string
		want     Kind
	}{
		{JSONRPC, 200, `{"error":{"code":200,"message":"Odoo Server Error","data":{"name":"odoo.exceptions.AccessError","message":"no"}}}`, Access},
		{JSONRPC, 200, `{"error":{"code":200,"message":"x","data":{"name":"odoo.exceptions.MissingError","message":"gone"}}}`, Missing},
		{JSON2, 403, `{"name":"odoo.exceptions.AccessError","message":"no"}`, Access},
		{JSON2, 401, `{"name":"werkzeug.exceptions.Unauthorized","message":"Invalid apikey"}`, Auth},
		{JSON2, 422, `{"name":"odoo.exceptions.ValidationError","message":"bad"}`, Validation},
		{JSON2, 404, `not json`, Missing},
	}
	for _, tc := range cases {
		srv, _ := server(t, func(r recorded) (int, string) {
			if r.body["params"] != nil && r.body["params"].(map[string]any)["method"] == "authenticate" {
				return 200, `{"result":7}`
			}
			return tc.status, tc.body
		})
		c, err := New(Config{URL: srv.URL, Protocol: tc.protocol, Database: "db", User: "u", APIKey: "secret", MaxResponse: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		err = c.Unlink(context.Background(), "x.y", []int64{1})
		if KindOf(err) != tc.want || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s %d: %v (kind %d), want kind %d", tc.protocol, tc.status, err, KindOf(err), tc.want)
		}
	}
}

func TestAuthenticateFalse(t *testing.T) {
	srv, _ := server(t, func(recorded) (int, string) { return 200, `{"result":false}` })
	c, _ := New(Config{URL: srv.URL, Protocol: JSONRPC, Database: "db", User: "u", APIKey: "bad", MaxResponse: 1 << 20})
	if err := c.Unlink(context.Background(), "x.y", []int64{1}); KindOf(err) != Auth {
		t.Fatalf("got %v, want an auth error", err)
	}
}

func TestNoRedirects(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer other.Close()
	srv, _ := server(t, func(recorded) (int, string) { return 200, "" })
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	c, _ := New(Config{URL: srv.URL, Protocol: JSON2, APIKey: "secret", MaxResponse: 1 << 20})
	if err := c.Unlink(context.Background(), "x.y", []int64{1}); err == nil {
		t.Fatal("redirect treated as success")
	}
	if leaked.Load() != 0 {
		t.Fatal("request followed the redirect")
	}
}

func TestResponseLimit(t *testing.T) {
	srv, _ := server(t, func(recorded) (int, string) { return 200, `[` + strings.Repeat(`1,`, 1000) + `1]` })
	c, _ := New(Config{URL: srv.URL, Protocol: JSON2, APIKey: "k", MaxResponse: 100})
	var out []int
	if err := c.SearchRead(context.Background(), "x.y", []any{}, nil, 0, "", &out); KindOf(err) != TooLarge {
		t.Fatalf("got %v, want TooLarge", err)
	}
}

func TestErrorsNeverCarryTheKey(t *testing.T) {
	for _, protocol := range []Protocol{JSONRPC, JSON2} {
		srv, _ := server(t, func(r recorded) (int, string) {
			if r.body["params"] != nil && r.body["params"].(map[string]any)["method"] == "authenticate" {
				return 200, `{"result":7}`
			}
			if protocol == JSON2 {
				return 400, `{"name":"x","message":"bad key s3cr3t-key"}`
			}
			return 200, `{"error":{"message":"x","data":{"name":"x","message":"bad key s3cr3t-key"}}}`
		})
		c, _ := New(Config{URL: srv.URL, Protocol: protocol, Database: "db", User: "u", APIKey: "s3cr3t-key", MaxResponse: 1 << 20})
		err := c.Unlink(context.Background(), "x.y", []int64{1})
		if err == nil || strings.Contains(err.Error(), "s3cr3t-key") {
			t.Errorf("%s: %v", protocol, err)
		}
	}
}

func TestMutationMustSucceed(t *testing.T) {
	for _, body := range []string{`false`, `<html>login</html>`} {
		srv, _ := server(t, func(recorded) (int, string) { return 200, body })
		c, _ := New(Config{URL: srv.URL, Protocol: JSON2, APIKey: "k", MaxResponse: 1 << 20})
		if err := c.Unlink(context.Background(), "x.y", []int64{1}); err == nil {
			t.Errorf("%s accepted as a successful unlink", body)
		}
	}
}

func TestHTTPOnlyReachesLoopback(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	srv, calls := server(t, func(recorded) (int, string) { return 200, `true` })
	c, _ := New(Config{URL: strings.Replace(srv.URL, "127.0.0.1", "LOCALHOST", 1), Protocol: JSON2, APIKey: "k", MaxResponse: 1 << 20})
	if err := c.Unlink(context.Background(), "x.y", []int64{1}); err != nil || len(*calls) != 1 {
		t.Fatalf("loopback call went elsewhere: %v", err)
	}
}
