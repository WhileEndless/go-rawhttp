#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
export RAWHTTP_ORIGIN_TLS_DIR
RAWHTTP_ORIGIN_TLS_DIR=$(mktemp -d)
compose=(docker compose -p "rawhttp-origins-$$" -f tests/origins/compose.yaml)
cleanup() {
  "${compose[@]}" down --timeout 2
  rm -f -- "$RAWHTTP_ORIGIN_TLS_DIR/cert.pem" "$RAWHTTP_ORIGIN_TLS_DIR/key.pem"
  rmdir -- "$RAWHTTP_ORIGIN_TLS_DIR"
}
trap cleanup EXIT
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
  -addext subjectAltName=IP:127.0.0.1,DNS:localhost \
  -keyout "$RAWHTTP_ORIGIN_TLS_DIR/key.pem" -out "$RAWHTTP_ORIGIN_TLS_DIR/cert.pem" 2>/dev/null
"${compose[@]}" up -d
apache_addr=$("${compose[@]}" port apache 80)
apache_tls_addr=$("${compose[@]}" port apache 443)
tomcat_addr=$("${compose[@]}" port tomcat 8080)
RAWHTTP_TEST_APACHE="http://$apache_addr" RAWHTTP_TEST_APACHE_TLS="https://$apache_tls_addr" \
RAWHTTP_TEST_APACHE_CA="$RAWHTTP_ORIGIN_TLS_DIR/cert.pem" RAWHTTP_TEST_TOMCAT="http://$tomcat_addr" \
  go test -race -count="${RAWHTTP_ORIGIN_TEST_COUNT:-1}" -run '^TestStaticOriginRanges$' -v ./tests/integration
