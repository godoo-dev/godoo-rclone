package odoo

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// Object is an attachment in a record folder.
type Object struct {
	fs       *Fs
	remote   string
	model    string
	recordID int64
	file     file
}

// Fs returns the parent Fs.
func (o *Object) Fs() fs.Info { return o.fs }

// String returns the remote path.
func (o *Object) String() string { return o.remote }

// Remote returns the remote path.
func (o *Object) Remote() string { return o.remote }

// ModTime is the attachment's last write in Odoo.
func (o *Object) ModTime(context.Context) time.Time { return o.file.modTime }

// Size is Odoo's recorded file size.
func (o *Object) Size() int64 { return int64(o.file.att.FileSize) }

// Storable reports that the object can be read.
func (o *Object) Storable() bool { return true }

// MimeType is Odoo's recorded MIME type.
func (o *Object) MimeType(context.Context) string {
	if o.file.att.Mimetype == "" {
		return "application/octet-stream"
	}
	return string(o.file.att.Mimetype)
}

// Hash returns Odoo's SHA-1 checksum of the content.
func (o *Object) Hash(_ context.Context, t hash.Type) (string, error) {
	if t != hash.SHA1 {
		return "", hash.ErrUnsupported
	}
	return string(o.file.att.Checksum), nil
}

// SetModTime is not supported: Odoo sets write dates itself.
func (o *Object) SetModTime(context.Context, time.Time) error { return fs.ErrorCantSetModTime }

// Open reads the attachment through the API, within max_size.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	limit := int64(o.fs.opt.MaxSize)
	if o.Size() > limit {
		return nil, fmt.Errorf("odoo: %s is larger than max_size (%v)", o.remote, o.fs.opt.MaxSize)
	}
	var rows []struct {
		Datas odooString `json:"datas"`
	}
	if err := o.fs.client.Read(ctx, "ir.attachment", []int64{o.file.att.ID}, []string{"datas"}, &rows); err != nil {
		return nil, mapError(err, fs.ErrorObjectNotFound)
	}
	if len(rows) != 1 {
		return nil, fs.ErrorObjectNotFound
	}
	data, err := base64.StdEncoding.DecodeString(string(rows[0].Datas))
	if err != nil {
		return nil, fmt.Errorf("odoo: invalid attachment content: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("odoo: %s is larger than max_size (%v)", o.remote, o.fs.opt.MaxSize)
	}
	start, end, err := byteRange(int64(len(data)), options)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data[start:end])), nil
}

// byteRange applies rclone's range and seek options to content of size bytes.
// End is exclusive.
func byteRange(size int64, options []fs.OpenOption) (start, end int64, err error) {
	start, end = 0, size
	for _, option := range options {
		switch x := option.(type) {
		case *fs.SeekOption:
			start, end = x.Offset, size
		case *fs.RangeOption:
			switch {
			case x.Start < 0: // the last End bytes
				start, end = size-x.End, size
			case x.End < 0: // from Start to the end
				start, end = x.Start, size
			default: // End is inclusive
				start, end = x.Start, x.End+1
			}
		default:
			if option.Mandatory() {
				return 0, 0, fmt.Errorf("odoo: unsupported open option %v", option)
			}
		}
	}
	start = min(max(start, 0), size)
	end = min(max(end, start), size)
	return start, end, nil
}

// Update replaces a detached attachment's content.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	if o.fs.opt.ReadOnly {
		return errReadOnly
	}
	data, err := o.fs.readUpload(in, src.Size())
	if err != nil {
		return err
	}
	return o.write(ctx, data)
}

func (o *Object) write(ctx context.Context, data []byte) error {
	if o.fs.opt.ReadOnly {
		return errReadOnly
	}
	if o.file.chatter {
		return fmt.Errorf("odoo: chatter attachments can't be replaced: %w", fs.ErrorPermissionDenied)
	}
	if err := o.checkStillIn(ctx, true); err != nil {
		return err
	}
	if err := o.fs.client.Write(ctx, "ir.attachment", []int64{o.file.att.ID},
		map[string]any{"datas": base64.StdEncoding.EncodeToString(data)}, writeContext); err != nil {
		return mapError(err, fs.ErrorObjectNotFound)
	}
	fresh, err := o.fs.reload(ctx, treePath{kind: kindEntry, model: o.model, id: o.recordID}, o.file.att.ID)
	if err != nil {
		return err
	}
	o.file = fresh.file
	return nil
}

// Remove deletes the attachment.
func (o *Object) Remove(ctx context.Context) error {
	if o.fs.opt.ReadOnly {
		return errReadOnly
	}
	if err := o.checkStillIn(ctx, false); err != nil {
		return err
	}
	if err := o.fs.client.Unlink(ctx, "ir.attachment", []int64{o.file.att.ID}); err != nil {
		return mapError(err, fs.ErrorObjectNotFound)
	}
	return nil
}

// checkStillIn verifies that the attachment still belongs to this record (as a
// detached attachment when detached is set) before it is changed.
func (o *Object) checkStillIn(ctx context.Context, detached bool) error {
	ns, err := o.fs.namespace(ctx, treePath{kind: kindRecord, model: o.model, id: o.recordID})
	if err != nil {
		return err
	}
	if (detached && !ns.hasDetached(o.file.att.ID)) || (!detached && !ns.hasAttachment(o.file.att.ID)) {
		return fmt.Errorf("odoo: %s is no longer in this folder: %w", o.remote, fs.ErrorObjectNotFound)
	}
	return nil
}

var (
	_ fs.Object    = (*Object)(nil)
	_ fs.MimeTyper = (*Object)(nil)
)
