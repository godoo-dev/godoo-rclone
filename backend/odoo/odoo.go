// Package odoo is an rclone backend that exposes Odoo records as folders of
// their attachments and chatter. Consumers register it by importing this
// package into their own rclone-based binary.
package odoo

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/godoo-dev/godoo-rclone/internal/odoorpc"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/hash"
)

func init() {
	fs.Register(&fs.RegInfo{
		Name:        "odoo",
		Description: "Odoo records, their attachments and chatter",
		NewFs:       NewFs,
		Options: []fs.Option{{
			Name:      "url",
			Help:      "Odoo base URL, for example https://example.odoo.com.\n\nMust use https; http is accepted only for loopback hosts.",
			Required:  true,
			Sensitive: true,
		}, {
			Name:      "protocol",
			Help:      "Odoo API to use.",
			Default:   "jsonrpc",
			Examples:  []fs.OptionExample{{Value: "jsonrpc", Help: "/jsonrpc with an API key (Odoo 18 and 19)"}, {Value: "json2", Help: "/json/2 with a bearer API key (Odoo 19)"}},
			Exclusive: true,
		}, {
			Name:      "database",
			Help:      "Odoo database. Required for jsonrpc; optional for json2.",
			Sensitive: true,
		}, {
			Name:      "user",
			Help:      "Odoo login of the API key's user. Required for jsonrpc.",
			Sensitive: true,
		}, {
			Name:       "api_key",
			Help:       "Odoo API key. Every call runs with this user's access rights.",
			Required:   true,
			IsPassword: true,
		}, {
			Name:    "read_only",
			Help:    "Refuse every change. Set to false to allow the supported writes.",
			Default: true,
		}, {
			Name:    "models",
			Help:    "Comma-separated models listed at the root, for example sale.order,project.task.\n\nLeave blank to list every model with chatter that the API key's user can read. Other models remain reachable by path.",
			Default: fs.CommaSepList{},
		}, {
			Name:     "list_limit",
			Help:     "Most records listed in a model folder, newest first. Older records remain reachable by path.",
			Default:  1000,
			Advanced: true,
		}, {
			Name:     "max_size",
			Help:     "Largest attachment read or written.",
			Default:  fs.SizeSuffix(25 * 1024 * 1024),
			Advanced: true,
		}},
	})
}

// Options are the backend's configuration.
type Options struct {
	URL       string          `config:"url"`
	Protocol  string          `config:"protocol"`
	Database  string          `config:"database"`
	User      string          `config:"user"`
	APIKey    string          `config:"api_key"`
	ReadOnly  bool            `config:"read_only"`
	Models    fs.CommaSepList `config:"models"`
	ListLimit int             `config:"list_limit"`
	MaxSize   fs.SizeSuffix   `config:"max_size"`
}

// Fs is an Odoo database seen as a tree of records.
type Fs struct {
	name     string
	root     string
	opt      Options
	client   *odoorpc.Client
	features *fs.Features

	discovered *modelCache // root models when opt.Models is empty
}

var errReadOnly = fmt.Errorf("odoo remote is read-only: %w", fs.ErrorPermissionDenied)

// NewFs creates an Fs from the config.
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	// Start read-only: an empty read_only value leaves this untouched.
	opt := &Options{ReadOnly: true}
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	key, err := obscure.Reveal(opt.APIKey)
	if err != nil {
		return nil, fmt.Errorf("odoo: couldn't decrypt api_key: %w", err)
	}
	if opt.MaxSize <= 0 || opt.ListLimit <= 0 {
		return nil, errors.New("odoo: max_size and list_limit must be positive")
	}
	for _, model := range opt.Models {
		if !modelRE.MatchString(model) {
			return nil, fmt.Errorf("odoo: invalid model %q in models", model)
		}
	}
	client, err := odoorpc.New(odoorpc.Config{
		URL:         opt.URL,
		Protocol:    odoorpc.Protocol(opt.Protocol),
		Database:    opt.Database,
		User:        opt.User,
		APIKey:      key,
		MaxResponse: int64(opt.MaxSize)/3*4 + 1<<20, // base64 content plus envelope
	})
	if err != nil {
		return nil, err
	}
	root = strings.Trim(path.Clean("/"+root), "/")
	f := &Fs{name: name, root: root, opt: *opt, client: client, discovered: newModelCache()}
	if parsePath(root).kind == kindInvalid {
		return nil, fmt.Errorf("odoo: invalid path %q", root)
	}
	f.features = (&fs.Features{
		ReadMimeType:            true,
		CanHaveEmptyDirectories: true,
	}).Fill(ctx, f)

	// A root naming a file returns its parent and fs.ErrorIsFile.
	if t := parsePath(root); t.kind == kindEntry || t.kind == kindChatter {
		_, err := f.findFile(ctx, t)
		if err == nil {
			f.root = path.Dir(root)
			return f, fs.ErrorIsFile
		}
		if !errors.Is(err, fs.ErrorObjectNotFound) {
			return nil, err
		}
	}
	return f, nil
}

// Name of the remote.
func (f *Fs) Name() string { return f.name }

// Root of the remote.
func (f *Fs) Root() string { return f.root }

// String describes the remote.
func (f *Fs) String() string { return "Odoo root '" + f.root + "'" }

// Features returns the optional features.
func (f *Fs) Features() *fs.Features { return f.features }

// Precision reports that modification times cannot be set.
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Hashes are Odoo's attachment checksums.
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.SHA1) }

// invalidPath parses as kindInvalid.
const invalidPath = "\x00"

// full returns remote's tree path. A remote with "." or ".." segments would
// leave the Fs root, so it maps to an invalid path.
func (f *Fs) full(remote string) string {
	for _, seg := range strings.Split(remote, "/") {
		if seg == "." || seg == ".." {
			return invalidPath
		}
	}
	return strings.Trim(path.Join(f.root, remote), "/")
}

// relative turns a full tree path into a path relative to the Fs root.
func (f *Fs) relative(full string) string {
	if f.root == "" {
		return full
	}
	return strings.TrimPrefix(strings.TrimPrefix(full, f.root), "/")
}

func mapError(err error, notFound error) error {
	switch odoorpc.KindOf(err) {
	case odoorpc.Access, odoorpc.Auth:
		return fmt.Errorf("%v: %w", err, fs.ErrorPermissionDenied)
	case odoorpc.Missing:
		return notFound
	}
	return err
}

func (f *Fs) namespace(ctx context.Context, t treePath) (*namespace, error) {
	ns, err := loadNamespace(ctx, f.client, t.model, t.id)
	if err != nil {
		return nil, mapError(err, fs.ErrorDirNotFound)
	}
	if ns == nil {
		return nil, fs.ErrorDirNotFound
	}
	return ns, nil
}

// List the entries of dir.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	full := f.full(dir)
	t := parsePath(full)
	join := func(name string) string { return f.relative(path.Join(full, name)) }
	var entries fs.DirEntries
	switch t.kind {
	case kindRoot:
		models, err := f.rootModels(ctx)
		if err != nil {
			return nil, err
		}
		for _, model := range models {
			entries = append(entries, fs.NewDir(join(model), time.Time{}))
		}
	case kindModel:
		var records []struct {
			ID int64 `json:"id"`
		}
		if err := f.client.SearchRead(ctx, t.model, []any{}, []string{"id"}, f.opt.ListLimit, "id desc", &records); err != nil {
			return nil, mapError(err, fs.ErrorDirNotFound)
		}
		for _, r := range records {
			entries = append(entries, fs.NewDir(join(strconv.FormatInt(r.ID, 10)), time.Time{}))
		}
	case kindRecord:
		ns, err := f.namespace(ctx, t)
		if err != nil {
			return nil, err
		}
		for _, d := range ns.chatter {
			entries = append(entries, fs.NewDir(join(d.name), d.date))
		}
		for i := range ns.detached {
			entries = append(entries, f.newObject(join(ns.detached[i].name), t, ns.detached[i]))
		}
	case kindEntry:
		ns, err := f.namespace(ctx, t)
		if err != nil {
			return nil, err
		}
		d := ns.chatterDir(t.name)
		if d == nil {
			if ns.detachedFile(t.name) != nil {
				return nil, fs.ErrorIsFile
			}
			return nil, fs.ErrorDirNotFound
		}
		for i := range d.files {
			entries = append(entries, f.newObject(join(d.files[i].name), t, d.files[i]))
		}
	default:
		return nil, fs.ErrorDirNotFound
	}
	return entries, nil
}

// findFile resolves a file path in the tree.
func (f *Fs) findFile(ctx context.Context, t treePath) (file, error) {
	if t.kind != kindEntry && t.kind != kindChatter {
		return file{}, fs.ErrorObjectNotFound
	}
	ns, err := f.namespace(ctx, t)
	if errors.Is(err, fs.ErrorDirNotFound) {
		return file{}, fs.ErrorObjectNotFound
	} else if err != nil {
		return file{}, err
	}
	if t.kind == kindEntry {
		if fl := ns.detachedFile(t.name); fl != nil {
			return *fl, nil
		}
		return file{}, fs.ErrorObjectNotFound
	}
	if d := ns.chatterDir(t.name); d != nil {
		if fl := d.file(t.file); fl != nil {
			return *fl, nil
		}
	}
	return file{}, fs.ErrorObjectNotFound
}

// NewObject finds the file at remote.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	t := parsePath(f.full(remote))
	fl, err := f.findFile(ctx, t)
	if err != nil {
		return nil, err
	}
	return f.newObject(remote, t, fl), nil
}

func (f *Fs) newObject(remote string, t treePath, fl file) *Object {
	return &Object{fs: f, remote: remote, model: t.model, recordID: t.id, file: fl}
}

// Put uploads a detached attachment, replacing one of the same name.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if f.opt.ReadOnly {
		return nil, errReadOnly
	}
	remote := src.Remote()
	t := parsePath(f.full(remote))
	if t.kind != kindEntry {
		return nil, fmt.Errorf("odoo: uploads go directly into a record folder: %w", fs.ErrorPermissionDenied)
	}
	data, err := f.readUpload(in, src.Size())
	if err != nil {
		return nil, err
	}
	ns, err := f.namespace(ctx, t)
	if err != nil {
		return nil, err
	}
	if existing := ns.detachedFile(t.name); existing != nil {
		o := f.newObject(remote, t, *existing)
		return o, o.write(ctx, data)
	}
	if err := validateNewName(t.name, ns, 0); err != nil {
		return nil, err
	}
	id, err := f.client.Create(ctx, "ir.attachment", map[string]any{
		"name":      t.name,
		"datas":     base64.StdEncoding.EncodeToString(data),
		"res_model": t.model,
		"res_id":    t.id,
	}, writeContext)
	if err != nil {
		return nil, mapError(err, fs.ErrorDirNotFound)
	}
	return f.reload(ctx, t, id)
}

// writeContext keeps Odoo from resizing uploaded images, so the stored bytes
// and their SHA-1 match what was sent.
var writeContext = map[string]any{"image_no_postprocess": true}

// reload returns the object for attachment id after a change.
func (f *Fs) reload(ctx context.Context, t treePath, id int64) (*Object, error) {
	ns, err := f.namespace(ctx, t)
	if err != nil {
		return nil, err
	}
	for _, fl := range ns.detached {
		if fl.att.ID == id {
			return f.newObject(f.relative(path.Join(t.model, strconv.FormatInt(t.id, 10), fl.name)), t, fl), nil
		}
	}
	return nil, fmt.Errorf("odoo: attachment %d not visible after the change", id)
}

// validateNewName applies the WebDAV naming rules to a new detached name:
// it must be a clean file name, not a chatter folder, and not collide with
// another detached attachment's name (except the attachment being renamed).
func validateNewName(name string, ns *namespace, self int64) error {
	if sanitizeFilename(name, 0) != name {
		return fmt.Errorf("odoo: %q is not a valid attachment name: %w", name, fs.ErrorPermissionDenied)
	}
	if ns.chatterDir(name) != nil {
		return fmt.Errorf("odoo: %q is a chatter folder: %w", name, fs.ErrorPermissionDenied)
	}
	for _, fl := range ns.detached {
		if fl.att.ID == self {
			continue
		}
		if fl.name == name || sanitizeFilename(string(fl.att.Name), fl.att.ID) == name {
			return fmt.Errorf("odoo: an attachment named %q already exists: %w", name, fs.ErrorPermissionDenied)
		}
	}
	return nil
}

func (f *Fs) readUpload(in io.Reader, size int64) ([]byte, error) {
	limit := int64(f.opt.MaxSize)
	if size > limit {
		return nil, fmt.Errorf("odoo: file is larger than max_size (%v)", f.opt.MaxSize)
	}
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("odoo: file is larger than max_size (%v)", f.opt.MaxSize)
	}
	return data, nil
}

// Mkdir succeeds for folders that already exist; Odoo folders are records and
// chatter messages, which this backend does not create.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	if f.opt.ReadOnly {
		return errReadOnly
	}
	full := f.full(dir)
	t := parsePath(full)
	switch t.kind {
	case kindRoot, kindModel:
		return nil
	case kindRecord:
		ok, err := recordExists(ctx, f.client, t.model, t.id)
		if err != nil {
			return mapError(err, fs.ErrorDirNotFound)
		}
		if ok {
			return nil
		}
	case kindEntry:
		ns, err := f.namespace(ctx, t)
		if err != nil {
			return err
		}
		if ns.chatterDir(t.name) != nil {
			return nil
		}
	}
	return fmt.Errorf("odoo: can't create folder %q: %w", full, fs.ErrorPermissionDenied)
}

// Rmdir is refused: folders are records and chatter messages.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	if f.opt.ReadOnly {
		return errReadOnly
	}
	return fmt.Errorf("odoo: can't remove folder %q: %w", f.full(dir), fs.ErrorPermissionDenied)
}

// Move renames a detached attachment within its record.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	so, ok := src.(*Object)
	if !ok || so.fs.client.Identity() != f.client.Identity() {
		return nil, fmt.Errorf("odoo: can only move within the same Odoo remote: %w", fs.ErrorPermissionDenied)
	}
	if f.opt.ReadOnly || so.fs.opt.ReadOnly {
		return nil, errReadOnly
	}
	t := parsePath(f.full(remote))
	if t.kind != kindEntry || t.model != so.model || t.id != so.recordID || so.file.chatter {
		return nil, fmt.Errorf("odoo: only detached attachments can be renamed, within their record: %w", fs.ErrorPermissionDenied)
	}
	ns, err := f.namespace(ctx, t)
	if err != nil {
		return nil, err
	}
	if !ns.hasDetached(so.file.att.ID) {
		return nil, fmt.Errorf("odoo: %s is no longer a detached attachment of this record: %w", so.remote, fs.ErrorObjectNotFound)
	}
	if ns.detachedFile(t.name) != nil {
		return nil, fmt.Errorf("odoo: %q already exists: %w", t.name, fs.ErrorPermissionDenied)
	}
	if err := validateNewName(t.name, ns, so.file.att.ID); err != nil {
		return nil, err
	}
	if err := f.client.Write(ctx, "ir.attachment", []int64{so.file.att.ID}, map[string]any{"name": t.name}, nil); err != nil {
		return nil, mapError(err, fs.ErrorObjectNotFound)
	}
	return f.reload(ctx, t, so.file.att.ID)
}

var (
	_ fs.Fs    = (*Fs)(nil)
	_ fs.Mover = (*Fs)(nil)
)
