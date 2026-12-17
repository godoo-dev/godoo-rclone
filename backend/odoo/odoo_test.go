package odoo

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/object"
)

func TestParsePath(t *testing.T) {
	cases := map[string]treePath{
		"":                                 {kind: kindRoot},
		"res.partner":                      {kind: kindModel, model: "res.partner"},
		"res.partner/7":                    {kind: kindRecord, model: "res.partner", id: 7},
		"res.partner/7/a.txt":              {kind: kindEntry, model: "res.partner", id: 7, name: "a.txt"},
		"res.partner/7/2026-01-02-9/b.pdf": {kind: kindChatter, model: "res.partner", id: 7, name: "2026-01-02-9", file: "b.pdf"},
		"Res.Partner":                      {kind: kindInvalid},
		"res.partner/07":                   {kind: kindInvalid},
		"res.partner/x":                    {kind: kindInvalid},
		"res.partner/7/a/b/c":              {kind: kindInvalid},
	}
	for in, want := range cases {
		if got := parsePath(in); got != want {
			t.Errorf("%q: %+v, want %+v", in, got, want)
		}
	}
}

func TestAllocateNames(t *testing.T) {
	atts := []attachment{
		{ID: 3, Name: "dup.txt"},
		{ID: 1, Name: "dup.txt"},
		{ID: 2, Name: "a/b\x01.txt"},
		{ID: 4, Name: ""},
		{ID: 5, Name: "2026-01-02-9"},
		{ID: 6, Name: "noext"},
		{ID: 7, Name: "noext (6)"},
	}
	files := allocateNames(atts, map[string]bool{"2026-01-02-9": true}, false)
	got := map[int64]string{}
	for _, f := range files {
		got[f.att.ID] = f.name
	}
	want := map[int64]string{
		1: "dup (1).txt",
		2: "a_b.txt",
		3: "dup (3).txt",
		4: "attachment-4",
		5: "2026-01-02-9 (5)",
		6: "noext",
		7: "noext (6)",
	}
	for id, name := range want {
		if got[id] != name {
			t.Errorf("attachment %d: %q, want %q", id, got[id], name)
		}
	}
}

// A read-only remote refuses every change before it sends any request.
func TestReadOnlyRefusesBeforeRPC(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }))
	defer srv.Close()
	f, err := NewFs(context.Background(), "odoo", "res.partner/1", fs.ConfigMap("odoo", options(t), "", configmap.Simple{
		"url": srv.URL, "protocol": "json2", "api_key": obscure.MustObscure("k"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	o := &Object{fs: f.(*Fs), remote: "a.txt", model: "res.partner", recordID: 1, file: file{att: attachment{ID: 9}, name: "a.txt"}}
	src := object.NewStaticObjectInfo("a.txt", time.Now(), 1, true, nil, nil)
	for name, err := range map[string]error{
		"put":    func() error { _, err := f.Put(ctx, strings.NewReader("x"), src); return err }(),
		"update": o.Update(ctx, strings.NewReader("x"), src),
		"remove": o.Remove(ctx),
		"move":   func() error { _, err := f.(fs.Mover).Move(ctx, o, "b.txt"); return err }(),
		"mkdir":  f.Mkdir(ctx, ""),
		"rmdir":  f.Rmdir(ctx, ""),
	} {
		if !errors.Is(err, fs.ErrorPermissionDenied) {
			t.Errorf("%s: %v, want permission denied", name, err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d requests reached Odoo", n)
	}
	feat := f.Features()
	if feat.Copy != nil || feat.DirMove != nil || feat.Purge != nil || feat.PutStream != nil || feat.Move == nil {
		t.Fatalf("unexpected optional features: %+v", feat)
	}
}

func TestMoveRefusesForeignObjects(t *testing.T) {
	cfg := func(key string) configmap.Mapper {
		return fs.ConfigMap("odoo", options(t), "", configmap.Simple{
			"url": "https://odoo.example.com", "protocol": "json2", "api_key": obscure.MustObscure(key), "read_only": "false",
		})
	}
	a, err := NewFs(context.Background(), "odoo", "res.partner/1", cfg("a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewFs(context.Background(), "odoo", "res.partner/1", cfg("b"))
	if err != nil {
		t.Fatal(err)
	}
	o := &Object{fs: b.(*Fs), remote: "a.txt", model: "res.partner", recordID: 1}
	if _, err := a.(fs.Mover).Move(context.Background(), o, "b.txt"); !errors.Is(err, fs.ErrorPermissionDenied) {
		t.Fatalf("move across keys: %v", err)
	}
}

func options(t *testing.T) fs.Options {
	t.Helper()
	info, err := fs.Find("odoo")
	if err != nil {
		t.Fatal(err)
	}
	return info.Options
}

func TestReadOnlyByDefault(t *testing.T) {
	for _, value := range []*string{nil, new(string)} {
		cfg := configmap.Simple{"url": "https://odoo.example.com", "protocol": "json2", "api_key": obscure.MustObscure("k")}
		if value != nil {
			cfg["read_only"] = *value
		}
		f, err := NewFs(context.Background(), "odoo", "", fs.ConfigMap("odoo", options(t), "", cfg))
		if err != nil {
			t.Fatal(err)
		}
		if !f.(*Fs).opt.ReadOnly {
			t.Errorf("read_only=%v: writes enabled", value)
		}
	}
}

func TestPathsStayUnderRoot(t *testing.T) {
	f := &Fs{root: "res.partner/7"}
	for _, remote := range []string{"../8/report.txt", "./a.txt", "a/../../8/x", ".."} {
		if got := parsePath(f.full(remote)); got.kind != kindInvalid {
			t.Errorf("%q resolved to %+v", remote, got)
		}
	}
	if got := parsePath(f.full("a.txt")); got.kind != kindEntry || got.id != 7 {
		t.Errorf("a.txt: %+v", got)
	}
}

func TestByteRange(t *testing.T) {
	cases := []struct {
		size       int64
		options    []fs.OpenOption
		start, end int64
	}{
		{10, nil, 0, 10},
		{10, []fs.OpenOption{&fs.RangeOption{Start: 2, End: 4}}, 2, 5},
		{10, []fs.OpenOption{&fs.RangeOption{Start: 7, End: -1}}, 7, 10},
		{10, []fs.OpenOption{&fs.RangeOption{Start: -1, End: 3}}, 7, 10},
		{10, []fs.OpenOption{&fs.RangeOption{Start: -1, End: 30}}, 0, 10},
		{10, []fs.OpenOption{&fs.RangeOption{Start: 20, End: 30}}, 10, 10},
		{10, []fs.OpenOption{&fs.SeekOption{Offset: 4}}, 4, 10},
		{0, []fs.OpenOption{&fs.SeekOption{Offset: 4}}, 0, 0},
	}
	for _, tc := range cases {
		start, end, err := byteRange(tc.size, tc.options)
		if err != nil || start != tc.start || end != tc.end {
			t.Errorf("size %d %v: [%d,%d) %v, want [%d,%d)", tc.size, tc.options, start, end, err, tc.start, tc.end)
		}
	}
}
