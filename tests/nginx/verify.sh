#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
export FIXTURE_DIR
FIXTURE_DIR=$(mktemp -d)
project="rawhttp-h1-$$"
compose=(docker compose -p "$project" -f compose.yaml)
cleanup() {
    "${compose[@]}" down >/dev/null
    rm -rf -- "$FIXTURE_DIR"
}
trap cleanup EXIT
chmod 755 "$FIXTURE_DIR"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost \
    -addext subjectAltName=IP:127.0.0.1,DNS:localhost -keyout "$FIXTURE_DIR/key.pem" -out "$FIXTURE_DIR/cert.pem" 2>/dev/null
dd if=/dev/urandom of="$FIXTURE_DIR/data.bin" bs=65536 count=8 status=none
(cd ../../cmd/rawhttp && go build -o "$FIXTURE_DIR/rawhttp" .)
cli="$FIXTURE_DIR/rawhttp"
"${compose[@]}" up -d --wait
origin="http://$("${compose[@]}" port nginx 8080)"
for _ in {1..50}; do
    if curl -fsS "$origin/data.bin" -o /dev/null; then break; fi
    sleep .1
done
for path in data.bin buffered stream; do
    "$cli" "$origin/$path" -o "$FIXTURE_DIR/out"
    cmp "$FIXTURE_DIR/data.bin" "$FIXTURE_DIR/out"
done
for port in 8080 8444; do
    mode=--http1.1
    scheme=http
    if [[ "$port" == 8444 ]]; then mode=--http2-prior-knowledge; scheme=https; fi
    url="$scheme://$("${compose[@]}" port nginx "$port")/data.bin"
    "$cli" --download -s -j 4 --chunk-size 64K "$mode" --cacert "$FIXTURE_DIR/cert.pem" -H "X-Fixture: range-$port" "$url" -o "$FIXTURE_DIR/out"
    cmp "$FIXTURE_DIR/data.bin" "$FIXTURE_DIR/out"
done
for pair in '8443 1.2' '8444 1.3'; do
    read -r port version <<< "$pair"
    url="https://$("${compose[@]}" port nginx "$port")/data.bin"
    "$cli" --cacert "$FIXTURE_DIR/cert.pem" --tls-min "$version" --tls-max "$version" "$url" -o "$FIXTURE_DIR/out"
    cmp "$FIXTURE_DIR/data.bin" "$FIXTURE_DIR/out"
done
for pair in '8081 http' '8444 https'; do
    read -r port scheme <<< "$pair"
    url="$scheme://$("${compose[@]}" port nginx "$port")/data.bin"
    "$cli" --cacert "$FIXTURE_DIR/cert.pem" --http2-prior-knowledge -m 10 -H "X-Fixture: h2-$scheme" "$url" -o "$FIXTURE_DIR/out"
    cmp "$FIXTURE_DIR/data.bin" "$FIXTURE_DIR/out"
done
for pair in '8443 --http1.1' '8444 --http2-prior-knowledge'; do
    read -r port mode <<< "$pair"
    address=$("${compose[@]}" port nginx "$port")
    "$cli" "$mode" --disable-sni --connect-ip 127.0.0.1 --cacert "$FIXTURE_DIR/cert.pem" \
        -H "X-Fixture: nosni-$port" "https://localhost:${address##*:}/data.bin" -o "$FIXTURE_DIR/out"
    cmp "$FIXTURE_DIR/data.bin" "$FIXTURE_DIR/out"
done
tls12="https://$("${compose[@]}" port nginx 8443)/data.bin"
if "$cli" --cacert "$FIXTURE_DIR/cert.pem" --tls-min 1.3 "$tls12" -o "$FIXTURE_DIR/out"; then
    echo "TLS 1.3 minimum was ignored" >&2
    exit 1
fi
printf 'GET /data.bin HTTP/1.0\r\nHost: localhost\r\n\r\n' > "$FIXTURE_DIR/old"
"$cli" --raw-response --raw-request "$FIXTURE_DIR/old" -m 4 "$origin" -o "$FIXTURE_DIR/wire"
printf 'HEAD /data.bin HTTP/1.1\r\nHost: localhost\r\n\r\n' > "$FIXTURE_DIR/head"
"$cli" --pipeline --raw-request "$FIXTURE_DIR/head" --raw-request "$FIXTURE_DIR/head" --raw-request "$FIXTURE_DIR/head" --output-dir "$FIXTURE_DIR/results" "$origin" > "$FIXTURE_DIR/rows"
target='/inspect%2Fpath?x=one+two&x=%2B&empty='
printf 'GET %s HTTP/1.1\r\nHost: virtual.example\r\nx-FiXtUrE: observed\r\nConnection: close\r\n\r\n' "$target" > "$FIXTURE_DIR/inspect.http"
"$cli" --cacert "$FIXTURE_DIR/cert.pem" --sni localhost --raw-request "$FIXTURE_DIR/inspect.http" --raw-response -m 5 -o "$FIXTURE_DIR/inspect.response" "$tls12"
printf 'GET /fixture%%GG HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' > "$FIXTURE_DIR/invalid.http"
code=0
"$cli" --http1.1 --raw-request "$FIXTURE_DIR/invalid.http" -f "$origin" || code=$?
test "$code" = 22
COOKIE_ADDR=$("${compose[@]}" port nginx 8444) WS_ADDR=$("${compose[@]}" port nginx 8080) WSS_ADDR=$("${compose[@]}" port nginx 8443) \
    go test -race -v -count=1 -timeout=30s ./testdata/websocket_proxy_test.go
"${compose[@]}" logs --no-color nginx > "$FIXTURE_DIR/access"
python3 - "$FIXTURE_DIR" <<'PY'
import json, pathlib, re, sys
root = pathlib.Path(sys.argv[1])
wire = (root/'wire').read_bytes()
assert wire.split(b'\r\n\r\n', 1)[1] == (root/'data.bin').read_bytes()
rows = [json.loads(line) for line in (root/'rows').read_text().splitlines()]
assert [(r['index'], r['status']) for r in rows] == list(enumerate([200]*3))
connections = []
for response in sorted((root/'results').glob('*.http')):
    connections.append(re.search(rb'X-Connection: (\d+)/(\d+)', response.read_bytes()).groups())
assert len({c[0] for c in connections}) == 1
assert [int(c[1]) for c in connections] == [1, 2, 3]
log = []
for line in (root/'access').read_text().splitlines():
    prefix, _, entry = line.partition('| ')
    if entry.startswith('{"connection"'):
        log.append(json.loads(entry))
for conn, seq in connections:
    assert any(e['connection'] == conn.decode() and e['sequence'] == int(seq)
               and e['request'] == 'HEAD /data.bin HTTP/1.1' and e['status'] == 200 for e in log)
for port, proto in [('8080', 'HTTP/1.1'), ('8444', 'HTTP/2.0')]:
    segments = [e for e in log if e['marker'] == 'range-' + port]
    assert len(segments) == 9 and all(e['status'] == 206 and e['request'].endswith(proto) for e in segments), segments
for marker, status in [('cookies', 200), ('cookies-spilled', 200), ('cookies-stream', 206)]:
    requests = [e for e in log if e['marker'] == marker]
    assert sorted((e['request'], e['tls'], e['status']) for e in requests) == [
        ('GET /cookies HTTP/1.1', 'TLSv1.3', status),
        ('GET /cookies HTTP/2.0', 'TLSv1.3', status),
    ], requests
for scheme in ['http', 'https']:
    record, = [e for e in log if e['marker'] == 'h2-' + scheme]
    assert record['request'] == 'GET /data.bin HTTP/2.0' and record['status'] == 200, record
    if scheme == 'https':
        assert (record['tls'], record['alpn']) == ('TLSv1.3', 'h2'), record
for port, alpn in [('8443', 'http/1.1'), ('8444', 'h2')]:
    record, = [e for e in log if e['marker'] == 'nosni-' + port]
    assert record['sni'] in ('', '-') and record['alpn'] == alpn and record['status'] == 200, record
for scheme in ('ws', 'wss'):
    for mode, suffix in [('echo', ''), ('interrupted', '?stop=mid-message')]:
        marker = f'ws-proxy-{scheme}-{mode}'
        entry, = [e for e in log if e['marker'] == marker]
        assert entry['status'] == 101 and entry['request'] == f'GET /websocket{suffix} HTTP/1.1', entry
        if scheme == 'wss':
            assert entry['tls'] == 'TLSv1.2', entry
        print("WebSocket proxy:", scheme, mode, entry['status'], entry['tls'])
observed, = [e for e in log if e['marker'] == 'observed']
assert observed['target'] == '/inspect%2Fpath?x=one+two&x=%2B&empty='
assert observed['uri'] == '/inspect/path' and observed['host'] == 'virtual.example'
assert observed['request_bytes'] == len((root/'inspect.http').read_bytes())
assert (observed['tls'], observed['sni'], observed['alpn']) == ('TLSv1.2', 'localhost', 'http/1.1')
head, body = (root/'inspect.response').read_bytes().split(b'\r\n\r\n', 1)
assert body == b'fixture received request\n'
headers = dict(line.split(b': ', 1) for line in head.split(b'\r\n')[1:])
for header, field in [(b'X-Observed-TLS', 'tls'), (b'X-Observed-Cipher', 'cipher'), (b'X-Observed-ALPN', 'alpn')]:
    assert headers[header] == observed[field].encode()
assert observed['cipher'] and observed['cipher'] != '-'
assert any(e['status'] == 400 and e['request'] == 'GET /fixture%GG HTTP/1.1' for e in log)
print("NGINX observation:", json.dumps(observed, sort_keys=True))
print("Verified payloads, TLS 1.2/1.3, HTTP/1.0 EOF and three ordered NGINX requests on one connection.")
PY
