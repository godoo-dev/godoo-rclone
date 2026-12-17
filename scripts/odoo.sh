#!/usr/bin/env bash
# Start or stop a throwaway Odoo for the integration tests.
#
#   scripts/odoo.sh up 18|19    start Odoo, print the test environment as KEY=value lines
#   scripts/odoo.sh down 18|19  remove its containers and network
#
# The database has the mail module, an admin API key and a "limited" internal
# user with its own key. Odoo listens on 127.0.0.1 only.
set -euo pipefail

action=${1:?usage: odoo.sh up|down 18|19}
version=${2:?usage: odoo.sh up|down 18|19}
case "$version" in 18|19) ;; *) echo "unsupported Odoo version $version" >&2; exit 2 ;; esac
name=godoo-rclone-odoo$version
port=$((18000 + version))
db=rclone

down() {
  docker rm -f "$name" "$name-db" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
}

if [ "$action" = down ]; then down; exit 0; fi
[ "$action" = up ] || { echo "unknown action $action" >&2; exit 2; }

down
docker network create "$name" >/dev/null
docker run -d --name "$name-db" --network "$name" --network-alias db \
  -e POSTGRES_USER=odoo -e POSTGRES_PASSWORD=odoo -e POSTGRES_DB=postgres postgres:16 >/dev/null
# The image's init server listens only on a socket; wait for TCP.
for _ in $(seq 60); do docker exec "$name-db" pg_isready -h 127.0.0.1 -U odoo >/dev/null 2>&1 && break; sleep 1; done

run=(docker run --rm -i --network "$name" "odoo:$version.0")
db_args=(--db_host db --db_user odoo --db_password odoo -d "$db")
"${run[@]}" odoo "${db_args[@]}" -i mail --without-demo=all --stop-after-init --no-http >/dev/null 2>&1

keys=$("${run[@]}" odoo shell "${db_args[@]}" --no-http 2>/dev/null <<'PY'
from datetime import timedelta
from odoo import fields
expiry = fields.Datetime.now() + timedelta(days=1)
Users = env["res.users"]
groups = "group_ids" if "group_ids" in Users._fields else "groups_id"
limited = Users.create({"name": "Limited", "login": "limited",
                        groups: [(6, 0, [env.ref("base.group_user").id])]})
Keys = env["res.users.apikeys"]
print("ODOO_API_KEY=" + Keys.with_user(env.ref("base.user_admin"))._generate(None, "rclone-test", expiry))
print("ODOO_LIMITED_API_KEY=" + Keys.with_user(limited)._generate(None, "rclone-test", expiry))
env.cr.commit()
PY
)

docker run -d --name "$name" --network "$name" -p "127.0.0.1:$port:8069" "odoo:$version.0" odoo \
  --db_host db --db_user odoo --db_password odoo -d "$db" --db-filter "^$db\$" >/dev/null
for _ in $(seq 120); do
  curl -fsS "http://127.0.0.1:$port/web/health" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "http://127.0.0.1:$port/web/health" >/dev/null

echo "ODOO_URL=http://127.0.0.1:$port"
echo "ODOO_DB=$db"
echo "ODOO_VERSION=$version"
grep -E '^ODOO_(LIMITED_)?API_KEY=' <<<"$keys"
