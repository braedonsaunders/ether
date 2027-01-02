#!/bin/sh
# Compares imported PostersPlus designs with the original. PostersPlus runs as a
# black box, settings in and picture out: its source is never read, copied or
# imported. It has no way out to the internet and needs no keys, since
# fixture_server.py answers in place of the services it asks.
#
# On a machine with Docker, in a copy of this folder:
#   1. put <art>-wide.png (1000x563), <art>-tall.png (500x750) and <art>-logo.png
#      in art/ for every "art" in titles.json;
#   2. ./up.sh
#   3. docker exec posters-look-fake python /rig/render.py   (designs.json -> out/)
#   4. ./up.sh down   removes the containers and their network.
# Then, in the repository, with those pictures as <dir>/ref/<id>.png beside
# designs.json, titles.json and art/:
#   ETHER_POSTERPLUS_FIDELITY=<dir> go test ./internal/overlays -run PostersPlusFidelity -v
# The numbers find what to look at; whether a design looks the same is decided by
# looking.
set -e
here=$(cd "$(dirname "$0")" && pwd)
hosts="api.themoviedb.org image.tmdb.org api.mdblist.com mdblist.com v3-cinemeta.strem.io images.metahub.space live.metahub.space upload.wikimedia.org commons.wikimedia.org"
docker rm -f posters-look-fake posters-look-ref >/dev/null 2>&1 || true
if [ "$1" = down ]; then
	docker network rm posters-look >/dev/null 2>&1 || true
	exit 0
fi
mkdir -p "$here/tls"
cd "$here/tls"
if [ ! -f srv.pem ]; then
	openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj /CN=posters-look-ca -addext keyUsage=critical,keyCertSign,cRLSign -keyout ca.key -out ca.pem 2>/dev/null
	openssl req -newkey rsa:2048 -nodes -subj /CN=fixture -keyout srv.key -out srv.csr 2>/dev/null
	echo "authorityKeyIdentifier=keyid" >ext
	echo "subjectAltName=$(for h in $hosts; do printf 'DNS:%s,' "$h"; done | sed 's/,$//')" >>ext
	openssl x509 -req -in srv.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 30 -extfile ext -out srv.pem 2>/dev/null
fi
docker network inspect posters-look >/dev/null 2>&1 || docker network create --internal posters-look >/dev/null
alias=""
for h in $hosts; do alias="$alias --network-alias $h"; done
# shellcheck disable=SC2086
docker run -d --name posters-look-fake --network posters-look --cpus 1 $alias -v "$here:/rig" \
	python:3.13-slim python -u /rig/fixture_server.py >/dev/null
docker run -d --name posters-look-ref --network posters-look --cpus 3 \
	-v "$here/tls/ca.pem:/etc/ssl/certs/ca-certificates.crt:ro" \
	-e SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt -e REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt \
	-e TMDB_API_KEY=fixture -e MDBLIST_API_KEY=fixture -e WEBP_QUALITY=95 \
	ghcr.io/umbraprojects/postersplus:dev >/dev/null
