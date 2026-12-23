package odoo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
)

const ownChatter = `{"message_ids":{"type":"one2many","relation":"mail.message"}}`

// fakeOdoo answers the two discovery calls over /json/2. A model whose fields
// entry is empty answers fields_get with a server error.
type fakeOdoo struct {
	mu        sync.Mutex
	available string // get_available_models result; empty means HTTP 500
	fields    map[string]string
	calls     map[string]int
	running   int
	peak      int
	delay     time.Duration
}

func (o *fakeOdoo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/json/2/")
	o.mu.Lock()
	o.calls[path]++
	o.running++
	if o.running > o.peak {
		o.peak = o.running
	}
	model, method, _ := strings.Cut(path, "/")
	body := o.fields[model]
	if method == "get_available_models" {
		body = o.available
	}
	o.mu.Unlock()
	time.Sleep(o.delay)
	if body == "" {
		w.WriteHeader(http.StatusInternalServerError)
	}
	// Leave the count before answering, so the client can't start its next call first.
	o.mu.Lock()
	o.running--
	o.mu.Unlock()
	_, _ = io.WriteString(w, body)
}

func (o *fakeOdoo) set(change func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	change()
}

func (o *fakeOdoo) count(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls[path]
}

func availableModels(models ...string) string {
	rows := make([]map[string]string, len(models))
	for i, m := range models {
		rows[i] = map[string]string{"model": m, "display_name": m}
	}
	out, _ := json.Marshal(rows)
	return string(out)
}

func newFakeOdoo(t *testing.T) (*fakeOdoo, string) {
	t.Helper()
	o := &fakeOdoo{
		available: availableModels("sale.order", "res.users", "res.country", "res.partner", "x_Custom", "x_other"),
		fields: map[string]string{
			"sale.order":  ownChatter,
			"res.partner": ownChatter,
			"res.country": `{}`,
			"res.users":   `{"message_ids":{"type":"one2many","relation":"mail.message","related":"partner_id.message_ids"}}`,
			"x_other":     `{"message_ids":{"type":"one2many","relation":"x_line"}}`,
		},
		calls: map[string]int{},
	}
	srv := httptest.NewServer(o)
	t.Cleanup(srv.Close)
	return o, srv.URL
}

func discoveryFs(t *testing.T, url string, extra configmap.Simple) fs.Fs {
	t.Helper()
	cfg := configmap.Simple{"url": url, "protocol": "json2", "api_key": obscure.MustObscure("k")}
	for k, v := range extra {
		cfg[k] = v
	}
	f, err := NewFs(context.Background(), "odoo", "", fs.ConfigMap("odoo", options(t), "", cfg))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

const availablePath = "ir.model/get_available_models"

func TestBlankModelsListsOwnChatter(t *testing.T) {
	for name, extra := range map[string]configmap.Simple{"unset": nil, "blank": {"models": ""}} {
		t.Run(name, func(t *testing.T) {
			o, url := newFakeOdoo(t)
			f := discoveryFs(t, url, extra)
			for i := 0; i < 2; i++ {
				entries, err := f.List(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(names(entries), " "); got != "res.partner sale.order" {
					t.Fatalf("root listing %q", got)
				}
			}
			if n := o.count(availablePath); n != 1 {
				t.Errorf("%d discoveries, want the second listing cached", n)
			}
			if n := o.count("x_Custom/fields_get"); n != 0 {
				t.Errorf("looked up a model name the tree can't hold")
			}
		})
	}
}

func TestConfiguredModelsSkipDiscovery(t *testing.T) {
	o, url := newFakeOdoo(t)
	f := discoveryFs(t, url, configmap.Simple{"models": "res.users,project.task"})
	entries, err := f.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(names(entries), " "); got != "res.users project.task" {
		t.Errorf("root listing %q", got)
	}
	if len(o.calls) != 0 {
		t.Errorf("requests sent: %v", o.calls)
	}
}

func TestDiscoveryFailureIsAnErrorAndRetried(t *testing.T) {
	cases := map[string]struct {
		breakIt func(o *fakeOdoo)
		want    error
	}{
		"model list fails":       {func(o *fakeOdoo) { o.available = "" }, nil},
		"one field lookup fails": {func(o *fakeOdoo) { o.fields["res.country"] = "" }, nil},
		"no field description":   {func(o *fakeOdoo) { o.fields["res.country"] = "null" }, nil},
		"not an internal user":   {func(o *fakeOdoo) { o.available = `[]` }, fs.ErrorPermissionDenied},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			o, url := newFakeOdoo(t)
			available := o.available
			tc.breakIt(o)
			f := discoveryFs(t, url, nil)
			entries, err := f.List(context.Background(), "")
			if err == nil || entries != nil {
				t.Fatalf("listing %v, error %v", names(entries), err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("error %v, want %v", err, tc.want)
			}
			o.set(func() { o.available, o.fields["res.country"] = available, `{}` })
			if entries, err := f.List(context.Background(), ""); err != nil || len(entries) != 2 {
				t.Errorf("after recovery: %v %v", names(entries), err)
			}
		})
	}
}

// rclone can treat a missing directory as an empty one, so an HTTP 404 (such as
// json2 against Odoo 18) must not become fs.ErrorDirNotFound.
func TestDiscoveryNotFoundIsNotAMissingDirectory(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := discoveryFs(t, srv.URL, nil).List(context.Background(), "")
	if err == nil || errors.Is(err, fs.ErrorDirNotFound) {
		t.Fatalf("error %v", err)
	}
}

func TestConcurrentRootListingsDiscoverOnce(t *testing.T) {
	o, url := newFakeOdoo(t)
	o.delay = 5 * time.Millisecond
	models := make([]string, 40)
	for i := range models {
		models[i] = "x_m" + strings.Repeat("a", i)
		o.fields[models[i]] = ownChatter
	}
	o.available = availableModels(models...)
	f := discoveryFs(t, url, nil)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if entries, err := f.List(context.Background(), ""); err != nil || len(entries) != len(models) {
				t.Errorf("%d entries, error %v", len(entries), err)
			}
		}()
	}
	wg.Wait()
	if n := o.count(availablePath); n != 1 {
		t.Errorf("%d discoveries, want 1", n)
	}
	if o.peak > discoveryConcurrency {
		t.Errorf("%d requests at once, want at most %d", o.peak, discoveryConcurrency)
	}
}

func TestWaitingListingHonorsItsContext(t *testing.T) {
	c := newModelCache()
	c.lock <- struct{}{} // another caller is discovering
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.get(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
}
