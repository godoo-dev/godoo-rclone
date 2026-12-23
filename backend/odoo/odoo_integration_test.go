package odoo

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/godoo-dev/godoo-rclone/internal/odoorpc"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
)

// These tests need a running Odoo; scripts/odoo.sh starts one and prints the
// environment. They are skipped when ODOO_URL is not set.

func odooEnv(t *testing.T) map[string]string {
	t.Helper()
	env := map[string]string{}
	for _, k := range []string{"ODOO_URL", "ODOO_DB", "ODOO_VERSION", "ODOO_API_KEY", "ODOO_LIMITED_API_KEY"} {
		env[k] = os.Getenv(k)
	}
	if env["ODOO_URL"] == "" {
		t.Skip("ODOO_URL not set; start Odoo with scripts/odoo.sh")
	}
	return env
}

func protocols(env map[string]string) []string {
	if v, _ := strconv.Atoi(env["ODOO_VERSION"]); v >= 19 {
		return []string{"jsonrpc", "json2"}
	}
	return []string{"jsonrpc"}
}

func newTestFs(t *testing.T, env map[string]string, protocol, user, key, root string, readOnly bool) (fs.Fs, error) {
	t.Helper()
	return newTestFsModels(t, env, protocol, user, key, root, readOnly, "res.partner")
}

func newTestFsModels(t *testing.T, env map[string]string, protocol, user, key, root string, readOnly bool, models string) (fs.Fs, error) {
	t.Helper()
	info, err := fs.Find("odoo")
	if err != nil {
		t.Fatal(err)
	}
	return NewFs(context.Background(), "odoo", root, fs.ConfigMap(info.Prefix, info.Options, "", configmap.Simple{
		"url":       env["ODOO_URL"],
		"protocol":  protocol,
		"database":  env["ODOO_DB"],
		"user":      user,
		"api_key":   obscure.MustObscure(key),
		"read_only": strconv.FormatBool(readOnly),
		"models":    models,
	}))
}

type fixture struct {
	partner  int64
	detached int64 // report.txt
	dupA     int64 // dup.txt
	dupB     int64 // dup.txt
	posted   int64 // scan.pdf, in a chatter message
	message  int64
	content  string
}

func seed(t *testing.T, env map[string]string) fixture {
	t.Helper()
	ctx := context.Background()
	c, err := odoorpc.New(odoorpc.Config{URL: env["ODOO_URL"], Protocol: odoorpc.JSONRPC, Database: env["ODOO_DB"],
		User: "admin", APIKey: env["ODOO_API_KEY"], MaxResponse: 1 << 24})
	if err != nil {
		t.Fatal(err)
	}
	must := func(id int64, err error) int64 {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	fx := fixture{content: "hello from odoo\n"}
	fx.partner = must(c.Create(ctx, "res.partner", map[string]any{"name": "rclone " + t.Name()}, nil))
	att := func(name, content string) int64 {
		return must(c.Create(ctx, "ir.attachment", map[string]any{
			"name": name, "res_model": "res.partner", "res_id": fx.partner,
			"datas": base64.StdEncoding.EncodeToString([]byte(content)),
		}, nil))
	}
	fx.detached = att("report.txt", fx.content)
	fx.dupA = att("dup.txt", "a")
	fx.dupB = att("dup.txt", "b")
	fx.posted = att("scan.pdf", "%PDF-1.4 test")
	fx.message = must(c.Create(ctx, "mail.message", map[string]any{
		"model": "res.partner", "res_id": fx.partner, "body": "scan attached",
		"message_type": "comment", "attachment_ids": []any{[]any{6, 0, []int64{fx.posted}}},
	}, nil))
	return fx
}

func recordRoot(fx fixture) string { return "res.partner/" + strconv.FormatInt(fx.partner, 10) }

func names(entries fs.DirEntries) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Remote())
	}
	return out
}

func TestOdooIntegration(t *testing.T) {
	env := odooEnv(t)
	for _, protocol := range protocols(env) {
		t.Run(protocol, func(t *testing.T) {
			ctx := context.Background()
			fx := seed(t, env)
			root := recordRoot(fx)
			ro, err := newTestFs(t, env, protocol, "admin", env["ODOO_API_KEY"], root, true)
			if err != nil {
				t.Fatal(err)
			}

			t.Run("layout", func(t *testing.T) {
				checkLayout(ctx, t, ro, fx, env, protocol)
			})

			t.Run("read", func(t *testing.T) {
				checkRead(ctx, t, ro, fx)
			})

			t.Run("read-only", func(t *testing.T) {
				o, err := ro.NewObject(ctx, "report.txt")
				if err != nil {
					t.Fatal(err)
				}
				src := object.NewStaticObjectInfo("new.txt", time.Now(), 1, true, nil, nil)
				for name, err := range map[string]error{
					"put":    func() error { _, err := ro.Put(ctx, strings.NewReader("x"), src); return err }(),
					"update": o.Update(ctx, strings.NewReader("x"), src),
					"remove": o.Remove(ctx),
					"mkdir":  ro.Mkdir(ctx, ""),
				} {
					if !errors.Is(err, fs.ErrorPermissionDenied) {
						t.Errorf("%s: %v, want permission denied", name, err)
					}
				}
				if _, err := ro.NewObject(ctx, "report.txt"); err != nil {
					t.Fatalf("read-only remote changed: %v", err)
				}
			})

			t.Run("write", func(t *testing.T) {
				checkWrite(ctx, t, ro, fx, env, protocol)
			})

			t.Run("not-found", func(t *testing.T) {
				f, err := newTestFs(t, env, protocol, "admin", env["ODOO_API_KEY"], "", true)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.List(ctx, "res.partner/999999999"); !errors.Is(err, fs.ErrorDirNotFound) {
					t.Errorf("missing record: %v", err)
				}
				if _, err := f.NewObject(ctx, recordRoot(fx)+"/absent.txt"); !errors.Is(err, fs.ErrorObjectNotFound) {
					t.Errorf("missing file: %v", err)
				}
				if _, err := newTestFs(t, env, protocol, "admin", env["ODOO_API_KEY"], recordRoot(fx)+"/report.txt", true); !errors.Is(err, fs.ErrorIsFile) {
					t.Errorf("root on a file: %v", err)
				}
			})

			t.Run("access", func(t *testing.T) {
				f, err := newTestFs(t, env, protocol, "limited", env["ODOO_LIMITED_API_KEY"], "", true)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.List(ctx, "ir.config_parameter"); !errors.Is(err, fs.ErrorPermissionDenied) {
					t.Errorf("model the user can't read: %v", err)
				}
				bad, err := newTestFs(t, env, protocol, "admin", "not-a-key", "", true)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := bad.List(ctx, "res.partner"); !errors.Is(err, fs.ErrorPermissionDenied) {
					t.Errorf("wrong key: %v", err)
				}
			})

			t.Run("discovery", func(t *testing.T) {
				checkDiscovery(ctx, t, env, protocol)
			})
		})
	}
}

// unreadableChatter has chatter, but only administrators can read it.
const unreadableChatter = "mail.blacklist"

// checkDiscovery lists the root without configured models, as an ordinary
// internal user and as the administrator.
func checkDiscovery(ctx context.Context, t *testing.T, env map[string]string, protocol string) {
	root := func(user, key string) ([]string, error) {
		f, err := newTestFsModels(t, env, protocol, user, key, "", true, "")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := f.List(ctx, "")
		return names(entries), err
	}
	limited, err := root("limited", env["ODOO_LIMITED_API_KEY"])
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"res.partner", "discuss.channel"} {
		if !contains(limited, model) {
			t.Errorf("%s is missing from %v", model, limited)
		}
	}
	for model, why := range map[string]string{
		"res.users":           "delegates its messages to res.partner",
		"res.country":         "has no chatter",
		"ir.config_parameter": "is not readable",
		unreadableChatter:     "has chatter but is not readable",
		"mail.thread":         "is abstract",
	} {
		if contains(limited, model) {
			t.Errorf("%s %s but is listed", model, why)
		}
	}
	admin, err := root("admin", env["ODOO_API_KEY"])
	if err != nil {
		t.Fatal(err)
	}
	if !contains(admin, unreadableChatter) {
		t.Errorf("%s is missing from the administrator's %v", unreadableChatter, admin)
	}
	if contains(admin, "fetchmail.server") {
		t.Error("fetchmail.server is listed, but its message_ids are outgoing mails, not chatter")
	}
	if got, err := root("admin", "not-a-key"); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("wrong key: listing %v, error %v", got, err)
	}
}

func checkLayout(ctx context.Context, t *testing.T, ro fs.Fs, fx fixture, env map[string]string, protocol string) {
	entries, err := ro.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := ""
	for _, e := range entries {
		if _, ok := e.(fs.Directory); ok {
			dir = e.Remote()
		}
	}
	wantDir := "-" + strconv.FormatInt(fx.message, 10)
	if !strings.HasSuffix(dir, wantDir) || len(dir) != len("2006-01-02")+len(wantDir) {
		t.Fatalf("chatter folder %q, want <date>%s", dir, wantDir)
	}
	want := []string{dir,
		"report.txt",
		"dup (" + strconv.FormatInt(fx.dupA, 10) + ").txt",
		"dup (" + strconv.FormatInt(fx.dupB, 10) + ").txt"}
	got := names(entries)
	if strings.Join(sortedCopy(got), "|") != strings.Join(sortedCopy(want), "|") {
		t.Fatalf("listing %v, want %v", got, want)
	}
	chatter, err := ro.List(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(chatter); len(got) != 1 || got[0] != dir+"/scan.pdf" {
		t.Fatalf("chatter listing %v", got)
	}
	top, err := newTestFs(t, env, protocol, "admin", env["ODOO_API_KEY"], "", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(mustList(t, top, "")); len(got) != 1 || got[0] != "res.partner" {
		t.Fatalf("root listing %v", got)
	}
	model, err := top.List(ctx, "res.partner")
	if err != nil || !contains(names(model), "res.partner/"+strconv.FormatInt(fx.partner, 10)) {
		t.Fatalf("model listing lacks the record: %v %v", err, names(model))
	}
}

func checkRead(ctx context.Context, t *testing.T, ro fs.Fs, fx fixture) {
	o, err := ro.NewObject(ctx, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := fstests.ReadObject(ctx, t, o, -1); got != fx.content {
		t.Fatalf("content %q", got)
	}
	if got := fstests.ReadObject(ctx, t, o, -1, &fs.RangeOption{Start: 6, End: 9}); got != "from" {
		t.Fatalf("range %q", got)
	}
	sum := sha1.Sum([]byte(fx.content))
	if h, _ := o.Hash(ctx, hash.SHA1); h != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha1 %q", h)
	}
	if o.Size() != int64(len(fx.content)) || o.(fs.MimeTyper).MimeType(ctx) != "text/plain" {
		t.Fatalf("size %d mime %q", o.Size(), o.(fs.MimeTyper).MimeType(ctx))
	}
}

func checkWrite(ctx context.Context, t *testing.T, ro fs.Fs, fx fixture, env map[string]string, protocol string) {
	rw, err := newTestFs(t, env, protocol, "admin", env["ODOO_API_KEY"], recordRoot(fx), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.Mkdir(ctx, ""); err != nil {
		t.Fatalf("mkdir on the record: %v", err)
	}
	item := fstest.NewItem("notes.txt", "first", time.Now())
	fstests.PutTestContents(ctx, t, rw, &item, "first", true)
	item = fstest.NewItem("notes.txt", "second version", time.Now())
	o := fstests.PutTestContents(ctx, t, rw, &item, "second version", true)

	if _, err := rw.Put(ctx, strings.NewReader("x"), object.NewStaticObjectInfo("dup.txt", time.Now(), 1, true, nil, nil)); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("put over a duplicated base name: %v", err)
	}
	chatterFile := firstChatterFile(ctx, t, rw)
	if err := chatterFile.Update(ctx, strings.NewReader("x"), object.NewStaticObjectInfo(chatterFile.Remote(), time.Now(), 1, true, nil, nil)); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("update of a chatter attachment: %v", err)
	}

	moved, err := rw.(fs.Mover).Move(ctx, o, "renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := fstests.ReadObject(ctx, t, moved, -1); got != "second version" {
		t.Fatalf("moved content %q", got)
	}
	if _, err := rw.(fs.Mover).Move(ctx, moved, "report.txt"); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("move onto an existing name: %v", err)
	}
	if _, err := rw.(fs.Mover).Move(ctx, moved, chatterFile.Remote()); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("move into chatter: %v", err)
	}
	// A read-only source is never changed, even through a writable destination.
	roObj, err := ro.NewObject(ctx, "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.(fs.Mover).Move(ctx, roObj, "stolen.txt"); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Errorf("move from a read-only remote: %v", err)
	}

	if err := moved.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if err := chatterFile.Remove(ctx); err != nil {
		t.Fatalf("remove chatter attachment: %v", err)
	}
	fstest.CheckListingWithPrecision(t, rw, []fstest.Item{
		fstest.NewItem("report.txt", fx.content, time.Now()),
		fstest.NewItem("dup ("+strconv.FormatInt(fx.dupA, 10)+").txt", "a", time.Now()),
		fstest.NewItem("dup ("+strconv.FormatInt(fx.dupB, 10)+").txt", "b", time.Now()),
	}, nil, fs.ModTimeNotSupported)
}

func firstChatterFile(ctx context.Context, t *testing.T, f fs.Fs) fs.Object {
	t.Helper()
	entries, err := f.List(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok {
			inner, err := f.List(ctx, d.Remote())
			if err != nil || len(inner) == 0 {
				t.Fatalf("chatter folder: %v", err)
			}
			return inner[0].(fs.Object)
		}
	}
	t.Fatal("no chatter folder")
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func mustList(t *testing.T, f fs.Fs, dir string) fs.DirEntries {
	t.Helper()
	entries, err := f.List(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}
