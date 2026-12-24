# godoo-rclone

An [rclone](https://rclone.org) backend for Odoo, as a Go module. Each Odoo
record appears as a folder holding its attachments and chatter. Any rclone
command then works on that data with the caller's own Odoo access rights: mount,
copy, sync, check, and serve (WebDAV, HTTP, SFTP and the rest).

Supported versions: Odoo 18 and 19, and rclone v1.69.1 or later (the floor in
`go.mod`). CI also tests the latest rclone release.

## Use it in your binary

The module registers an `odoo` backend. Import the package into an
rclone-based program and run rclone's command line as usual:

```go
package main

import (
	_ "github.com/godoo-dev/godoo-rclone/backend/odoo"
	_ "github.com/rclone/rclone/backend/all" // optional: the standard backends
	"github.com/rclone/rclone/cmd"
	_ "github.com/rclone/rclone/cmd/all"
)

func main() { cmd.Main() }
```

URI routing, packaging and distribution belong to the program that links the
module.

## Configuration

| Option | Meaning |
| --- | --- |
| `url` | Odoo base URL. Must use `https`; `http` is accepted only for loopback hosts. |
| `protocol` | `jsonrpc` (default): `/jsonrpc` with an API key, for Odoo 18 and 19. `json2`: Odoo 19's `/json/2` API with the key as a bearer token. |
| `database` | Database name. Required for `jsonrpc`; for `json2`, sent as `X-Odoo-Database` when set. |
| `user` | Login of the key's user. Required for `jsonrpc`. |
| `api_key` | Odoo API key. Every call runs as this user, so Odoo's access rights and record rules decide what is visible. |
| `read_only` | `true` by default: every change is refused before anything is sent to Odoo. |
| `models` | Comma-separated models listed at the root, for example `sale.order,project.task`. When blank or unset, the root lists [every model with chatter](#models-at-the-root) that the user can read. Other models are still reachable by path. |
| `list_limit` | The most records a model folder lists, newest first (default 1000). Older records are still reachable by path. |
| `max_size` | The largest attachment read or written (default 25 MiB). |

Example `rclone.conf`:

```ini
[odoo]
type = odoo
url = https://example.odoo.com
protocol = json2
api_key = <obscured with rclone obscure>
models = sale.order,project.task
```

The client follows no redirects and keeps the API key out of rclone's
`--dump` output. Odoo error messages are passed through; request bodies never
are.

## Models at the root

<!-- atlas: base/available-models-internal-user -->
<!-- atlas: mail/message-ids-delegated-or-foreign -->
Leave `models` unset to list every model that has chatter and that the API
key's user can read. This works for any internal user, on both protocols, and
needs no administration rights. It leaves out:

- abstract and transient (wizard) models;
- models that only show another model's chatter, such as `res.users`, whose
  messages belong to `res.partner`;
- models whose technical name has characters other than lowercase letters,
  digits, `_` and `.`.

The first root listing asks Odoo for the readable models, then sends one small
request for each, at most 8 at a time. The result is kept for as long as rclone
keeps the remote open, so restart a long-running mount or server to pick up
newly installed apps or changed access rights.

If any of these requests fails, listing the root fails and the next listing
tries again. It also fails for portal users, because Odoo reports readable
models only to internal users. To avoid discovery, set `models`.

## Layout

```
<model>/                                  records, newest first (list_limit)
<model>/<id>/                             one record
<model>/<id>/<file>                       attachment not posted in chatter
<model>/<id>/<YYYY-MM-DD>-<message id>/   a chatter message with attachments
<model>/<id>/<YYYY-MM-DD>-<message id>/<file>
```

- Attachments are binary `ir.attachment` records of the record that are not
  stored in a field. Attachments of a chatter message the caller can see
  appear in that message's folder, even when stored against another record.
- Names drop control characters and replace `/` and `\` with `_`. Empty names
  become `attachment-<id>`. When two attachments share a name, each gets
  ` (<id>)` before its extension.
- Rendering message text and relationship shortcuts are not part of this version.

## Files

- **Size, type, time:** from Odoo's `file_size`, `mimetype` and `write_date`.
  Modification times can't be set.
- **Hash:** SHA-1, from Odoo's attachment `checksum`. Because times can't be
  set, use `--checksum` with `rclone sync` and `copy` to catch same-size
  changes.
- **Content:** read and written through the API, within `max_size`. Ranged reads
  are served from the fetched content. Download through Odoo's web routes is
  not supported.

## Writes

With `read_only = false`:

| Target | Allowed |
| --- | --- |
| Attachment not in chatter | Upload (create or replace), delete, rename within the same record |
| Chatter attachment | Delete |
| Folders | None. Creating a folder that already exists succeeds, because `sync` asks for it. |

A rename keeps the name rules above: it fails when the name is taken or is a
chatter folder. Uploads tell Odoo not to resize images, so the stored bytes
and their SHA-1 match the upload. rclone's own `moveto` deletes an existing
destination before it asks the backend to rename, so `moveto` over an existing
file replaces it.

Lookups and changes are separate API calls, so a concurrent change made in Odoo
can still race with a write.

## Development

Run `scripts/check.sh` from the module root. It checks formatting with
`gofmt`, rejects functions with cyclomatic complexity above 20 (including
tests) with `gocyclo`, then runs `go vet` and `go test`. Go downloads the
pinned checker on first use.

```sh
scripts/check.sh                         # offline
eval "$(scripts/odoo.sh up 19 | sed 's/^/export /')"
go test ./backend/... -run Integration   # against Odoo 18 or 19
scripts/odoo.sh down 19
```

`scripts/odoo.sh` starts Odoo and PostgreSQL in Docker, on 127.0.0.1 only, with
the mail module, an admin key and a limited user.

### rclone's fstests

rclone's standard suite (`fstests.Run`) creates a random folder under the test
root and later removes it. This backend has no folders to create, so the suite
can't run as a whole. The integration tests use its helpers instead:
`fstests.PutTestContents` (upload, then check size and SHA-1),
`fstests.ReadObject` (full and ranged reads) and
`fstest.CheckListingWithPrecision`.

The suite's tests not run here, and why:

- Folder creation and removal, `Purge`, `DirMove` and `Copy`: not supported.
- Setting modification times: Odoo sets `write_date` itself.
- Streamed uploads of unknown size, and multipart uploads: not supported.
- Arbitrary nested paths: the tree is fixed at model, record and chatter levels.

## Releases

A release is a git tag on this repository; Go fetches the module through the
Go module proxy, and there are no binary assets. The owner runs the **Release**
workflow from `main` with the version (`vMAJOR.MINOR.PATCH`, optionally
`-rc.N` for a pre-release) and the full commit SHA to release. It:

1. Checks the request: dispatched from `main`, the SHA is the dispatched
   commit, and the tag doesn't exist yet.
2. Runs CI on that commit, including the latest-rclone job, so the result
   depends on rclone's current release.
3. Waits for approval in the `go-release` environment, then creates the tag and
   a GitHub Release (marked pre-release for `-rc.N`). A repository ruleset
   blocks moving or deleting `v*` tags.
4. Runs `go get` of the new tag in a fresh module through `proxy.golang.org`
   and the checksum database, checks that the proxy serves the tagged commit,
   and runs a program that finds the registered `odoo` backend.

Tags and proxy entries are permanent. If the check fails, fix the cause or
re-run it with `verify_only` (same version and the tagged SHA); never move or
reuse a tag. To withdraw a bad version, publish a new one with a `retract`
directive in `go.mod`.

## Bugs and requests

Report bugs and requests in this repository's
[issues](https://github.com/godoo-dev/godoo-rclone/issues). Pull requests are
not accepted; only collaborators can open them.

## License

LGPL-3.0. See [LICENSE](LICENSE).
