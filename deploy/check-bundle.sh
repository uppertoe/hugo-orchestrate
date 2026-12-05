#!/usr/bin/env bash
#
# check-bundle.sh: switch on the orchestrator bundle that ships in a fresh
# copy of server-instance-template (the bundle's one canonical copy), add one
# site block as the static-site template's `make snippet` writes it, and run the server's own checks over the result:
# the route renderer, the template consistency and image-pin checks,
# `docker compose config`, and (when the template's scaffold ships it) the
# Caddy adapt check. A bundle that a server's CI would refuse fails here
# first.
#
#   deploy/check-bundle.sh [path-to-server-instance-template]
#
# Without a path it clones uppertoe/server-instance-template with its
# scaffold submodule into a temporary folder. Needs git, Docker and Python 3.

set -euo pipefail

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail() { echo "check-bundle: $*" >&2; exit 1; }

if [ -n "${1:-}" ]; then
  git clone -q --recurse-submodules "$1" "$WORK/server"
else
  git clone -q --depth 1 --recurse-submodules --shallow-submodules \
    https://github.com/uppertoe/server-instance-template.git "$WORK/server"
fi
cd "$WORK/server"

[ -f apps/orchestrator/orchestrator.caddy.disabled ] \
  || fail "the template no longer ships apps/orchestrator/orchestrator.caddy.disabled"
mv apps/orchestrator/orchestrator.caddy.disabled apps/orchestrator/orchestrator.caddy

# Enable the app the way its README says: one include line.
python3 - <<'PY'
import pathlib, re
p = pathlib.Path("docker-compose.yml")
text = p.read_text()
line = "  - apps/orchestrator/docker-compose.yml\n"
if line not in text:
    text = re.sub(r"(  - \.generated/caddy/networks\.yml\n)", r"\1" + line.replace("\\", "\\\\"), text, count=1)
    assert line in text, "could not add the include line"
p.write_text(text)
PY

# One site, as `make snippet` in vps-static-site-template prints it for a
# public site with a protected section: the error pages, the public marker
# for the open paths and the role guard.
python3 - <<'PY'
import pathlib
p = pathlib.Path("apps/orchestrator/sites.yaml")
p.write_text(p.read_text().replace("sites: []", """sites:
  - slug: handbook
    repo: https://github.com/example-org/handbook.git
    branch: main
    publish_dir: handbook
    hugo_env: production
    auth:
      token_env: SITES_GIT_TOKEN
    webhook:
      provider: github
      secret_env: HANDBOOK_WEBHOOK_SECRET"""))
PY
cat >> apps/orchestrator/orchestrator.caddy <<'EOF'

# Handbook (example-org/handbook, publish_dir "handbook"), built by the orchestrator.
# scaffold-app: handbook
# scaffold-app-label: "Handbook"
handbook.{$DOMAIN} {
	import error_pages /srv/www/handbook
	root * /srv/www/handbook

	@protected path /staff /staff/*
	handle @protected {
		import role_gate "handbook" "user"
		file_server
	}

	handle {
		# scaffold-lint: open-path -- /*: public apart from its protected sections, which the build keeps out of public pages
		file_server
	}
}
EOF

echo "== render the routes"
bash scaffold/docker/render-caddy-routes.sh >/dev/null || fail "the scaffold's renderer refused the bundle (see above)"

echo "== template consistency"
bash scaffold/scripts/server/check-template-consistency.sh

echo "== image pins"
bash scaffold/scripts/server/check-image-pins.sh

echo "== docker compose config"
printf 'DOMAIN=example.com\n' > .env
docker compose config -q || fail "docker compose config refused the bundle"

if [ -f scaffold/scripts/server/check-caddy-adapt.sh ]; then
  echo "== caddy adapt"
  bash scaffold/scripts/server/check-caddy-adapt.sh
else
  echo "== caddy adapt: skipped, because the template's scaffold does not ship check-caddy-adapt.sh yet"
fi

echo "check-bundle: the bundle passes the server template's checks."
