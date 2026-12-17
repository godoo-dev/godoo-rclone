package odoo

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/godoo-dev/godoo-rclone/internal/odoorpc"
)

// The record layout is the one Godoo's MCP WebDAV endpoint used:
//
//	<model>/<id>/<file>                          detached attachment
//	<model>/<id>/<YYYY-MM-DD>-<message id>/<file> attachment posted in chatter

var (
	modelRE         = regexp.MustCompile(`^[a-z0-9_]+(?:\.[a-z0-9_]+)*$`)
	idRE            = regexp.MustCompile(`^[1-9][0-9]*$`)
	xmlControlRE    = regexp.MustCompile("[\x00-\x08\x0B\x0C\x0E-\x1F\x7F]")
	attachmentField = []string{"id", "name", "mimetype", "file_size", "create_date", "write_date", "checksum"}
)

// pathKind is how deep a path reaches into the tree.
type pathKind int

const (
	kindRoot    pathKind = iota // ""
	kindModel                   // <model>
	kindRecord                  // <model>/<id>
	kindEntry                   // <model>/<id>/<name>: detached file or chatter folder
	kindChatter                 // <model>/<id>/<chatter dir>/<name>
	kindInvalid
)

type treePath struct {
	kind  pathKind
	model string
	id    int64
	name  string // entry name, or the chatter dir for kindChatter
	file  string // file name within a chatter dir
}

func parsePath(p string) treePath {
	p = strings.Trim(p, "/")
	if p == "" {
		return treePath{kind: kindRoot}
	}
	segs := strings.Split(p, "/")
	if !modelRE.MatchString(segs[0]) {
		return treePath{kind: kindInvalid}
	}
	t := treePath{kind: kindModel, model: segs[0]}
	if len(segs) == 1 {
		return t
	}
	if !idRE.MatchString(segs[1]) {
		return treePath{kind: kindInvalid}
	}
	id, err := strconv.ParseInt(segs[1], 10, 64)
	if err != nil {
		return treePath{kind: kindInvalid}
	}
	t.kind, t.id = kindRecord, id
	switch len(segs) {
	case 2:
		return t
	case 3:
		t.kind, t.name = kindEntry, segs[2]
		return t
	case 4:
		t.kind, t.name, t.file = kindChatter, segs[2], segs[3]
		return t
	}
	return treePath{kind: kindInvalid}
}

type attachment struct {
	ID         int64      `json:"id"`
	Name       odooString `json:"name"`
	Mimetype   odooString `json:"mimetype"`
	FileSize   odooInt    `json:"file_size"`
	CreateDate odooString `json:"create_date"`
	WriteDate  odooString `json:"write_date"`
	Checksum   odooString `json:"checksum"`
}

type message struct {
	ID            int64      `json:"id"`
	Date          odooString `json:"date"`
	AttachmentIDs []int64    `json:"attachment_ids"`
}

// file is an attachment placed in the tree under a display name.
type file struct {
	att     attachment
	name    string
	modTime time.Time
	chatter bool
}

type chatterDir struct {
	name  string
	date  time.Time
	files []file
}

// namespace is the folder of one record.
type namespace struct {
	detached  []file
	baseNames map[string]bool // sanitized names of detached attachments
	chatter   []chatterDir
}

func (ns *namespace) detachedFile(name string) *file {
	for i := range ns.detached {
		if ns.detached[i].name == name {
			return &ns.detached[i]
		}
	}
	return nil
}

func (ns *namespace) hasDetached(id int64) bool {
	for _, fl := range ns.detached {
		if fl.att.ID == id {
			return true
		}
	}
	return false
}

func (ns *namespace) hasAttachment(id int64) bool {
	if ns.hasDetached(id) {
		return true
	}
	for _, d := range ns.chatter {
		for _, fl := range d.files {
			if fl.att.ID == id {
				return true
			}
		}
	}
	return false
}

func (ns *namespace) chatterDir(name string) *chatterDir {
	for i := range ns.chatter {
		if ns.chatter[i].name == name {
			return &ns.chatter[i]
		}
	}
	return nil
}

func (d *chatterDir) file(name string) *file {
	for i := range d.files {
		if d.files[i].name == name {
			return &d.files[i]
		}
	}
	return nil
}

// recordExists asks Odoo whether the caller can see the record. A plain read
// of an id can echo ids that do not exist, so this searches instead.
func recordExists(ctx context.Context, c *odoorpc.Client, model string, id int64) (bool, error) {
	n, err := c.SearchCount(ctx, model, []any{[]any{"id", "=", id}})
	return n > 0, err
}

// loadNamespace reads the record's attachments and attachment-bearing chatter
// messages as the caller. It returns nil when the record is not visible.
func loadNamespace(ctx context.Context, c *odoorpc.Client, model string, id int64) (*namespace, error) {
	ok, err := recordExists(ctx, c, model, id)
	if err != nil || !ok {
		return nil, err
	}
	var messages []message
	if err := c.SearchRead(ctx, "mail.message", []any{
		[]any{"model", "=", model},
		[]any{"res_id", "=", id},
		[]any{"attachment_ids", "!=", false},
	}, []string{"id", "date", "attachment_ids"}, 0, "date asc, id asc", &messages); err != nil {
		return nil, err
	}
	var direct []attachment
	if err := c.SearchRead(ctx, "ir.attachment", []any{
		[]any{"res_model", "=", model},
		[]any{"res_id", "=", id},
		[]any{"res_field", "=", false},
		[]any{"type", "=", "binary"},
	}, attachmentField, 0, "id asc", &direct); err != nil {
		return nil, err
	}
	byID := make(map[int64]attachment, len(direct))
	for _, a := range direct {
		byID[a.ID] = a
	}
	// Messages can carry attachments stored against other records.
	var missing []int64
	seen := map[int64]bool{}
	for _, m := range messages {
		for _, aid := range m.AttachmentIDs {
			if _, ok := byID[aid]; !ok && !seen[aid] {
				seen[aid] = true
				missing = append(missing, aid)
			}
		}
	}
	if len(missing) > 0 {
		var extra []attachment
		if err := c.SearchRead(ctx, "ir.attachment", []any{
			[]any{"id", "in", missing},
			[]any{"res_field", "=", false},
			[]any{"type", "=", "binary"},
		}, attachmentField, 0, "id asc", &extra); err != nil {
			return nil, err
		}
		for _, a := range extra {
			byID[a.ID] = a
		}
	}

	ns := &namespace{baseNames: map[string]bool{}}
	inChatter := map[int64]bool{}
	rootReserved := map[string]bool{}
	for _, m := range messages {
		var linked []attachment
		for _, aid := range m.AttachmentIDs {
			if a, ok := byID[aid]; ok {
				linked = append(linked, a)
				inChatter[aid] = true
			}
		}
		if len(linked) == 0 {
			continue
		}
		date := parseOdooTime(string(m.Date))
		name := utcDatePrefix(date) + "-" + strconv.FormatInt(m.ID, 10)
		ns.chatter = append(ns.chatter, chatterDir{
			name:  name,
			date:  date,
			files: allocateNames(linked, map[string]bool{}, true),
		})
		rootReserved[name] = true
	}
	var detached []attachment
	for _, a := range direct {
		if !inChatter[a.ID] {
			detached = append(detached, a)
			ns.baseNames[sanitizeFilename(string(a.Name), a.ID)] = true
		}
	}
	ns.detached = allocateNames(detached, rootReserved, false)
	return ns, nil
}

func sanitizeFilename(raw string, id int64) string {
	cleaned := strings.TrimSpace(strings.NewReplacer("/", "_", "\\", "_").Replace(xmlControlRE.ReplaceAllString(raw, "")))
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "attachment-" + strconv.FormatInt(id, 10)
	}
	return cleaned
}

func disambiguateName(base string, id int64) string {
	suffix := " (" + strconv.FormatInt(id, 10) + ")"
	if dot := strings.LastIndex(base, "."); dot > 0 && dot < len(base)-1 {
		return base[:dot] + suffix + base[dot:]
	}
	return base + suffix
}

// allocateNames gives each attachment a unique name: its sanitized name when
// no other attachment or reserved name uses it, else the name with " (<id>)".
func allocateNames(atts []attachment, reserved map[string]bool, chatter bool) []file {
	sorted := append([]attachment(nil), atts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	bases := make([]string, len(sorted))
	counts := map[string]int{}
	for i, a := range sorted {
		bases[i] = sanitizeFilename(string(a.Name), a.ID)
		counts[bases[i]]++
	}
	assigned := make([]string, len(sorted))
	for i := range sorted {
		if counts[bases[i]] == 1 && !reserved[bases[i]] {
			assigned[i] = bases[i]
			reserved[bases[i]] = true
		}
	}
	for i, a := range sorted {
		if assigned[i] != "" {
			continue
		}
		candidate := disambiguateName(bases[i], a.ID)
		for reserved[candidate] {
			candidate += " (" + strconv.FormatInt(a.ID, 10) + ")"
		}
		assigned[i] = candidate
		reserved[candidate] = true
	}
	files := make([]file, len(sorted))
	for i, a := range sorted {
		mod := parseOdooTime(string(a.WriteDate))
		if mod.IsZero() {
			mod = parseOdooTime(string(a.CreateDate))
		}
		files[i] = file{att: a, name: assigned[i], modTime: mod, chatter: chatter}
	}
	return files
}

func parseOdooTime(v string) time.Time {
	if v == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00"} {
		if t, err := time.ParseInLocation(layout, v, time.UTC); err == nil {
			return t
		}
	}
	return time.Time{}
}

func utcDatePrefix(t time.Time) string {
	if t.IsZero() {
		return "0000-00-00"
	}
	return t.UTC().Format("2006-01-02")
}
