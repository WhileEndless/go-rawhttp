# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.1.0] - 2026-12-01

- HTTP/1.1 adds ordered pipelining, exact raw response streams, and optional capture of length mismatches on connections declared nonpersistent.
- HTTP/2 preserves repeated fields and their order, supports prior knowledge over cleartext and classic CONNECT authority form, and isolates response and flow-control failures across streams.
- HTTP/1.1 and HTTP/2 WebSockets support streamed text and binary messages, partial receives, context cancellation, and bounded close handling.
- Structured HTTP streaming, multipart uploads, disk-backed responses, and response size limits improve control over large transfers.
- TLS, proxy and connection handling include verified origin identity, IDNA normalization, independent proxy trust, and more precise errors and timing.
- The CLI adds raw capture, pipeline and body mismatch controls, plus richer JSON, XML and HTML diagnostics.

- HTTP/2 WebSocket peer-close handling releases the dedicated connection, observes receive cancellation, and wakes close-frame writers waiting for transport completion.

- HTTP/2 WebSocket receives classify frame validation errors, retain the parser cause and send a bounded 1002 close attempt. Invalid UTF-8 close reasons use 1007.

- Invalid UTF-8 in received WebSocket text closes both transports with a bounded 1007 reply attempt and preserves the received prefix and error causes.

- HTTP/2 WebSocket buffered receives preserve the message type and captured bytes on errors and support a per-read context.

- HTTP/1.1 and HTTP/2 WebSocket message uploads stream text from an `io.Reader` and validate UTF-8 across source read boundaries.

- HTTP/1.1 WebSocket binary uploads now stream from an `io.Reader` with optional context cancellation. HTTP/1.1 and HTTP/2 share source count and no-progress validation.

- The CLI accepts `--capture-mismatched-body` for stored HTTP exchanges, writes the received payload on length errors, and reports the failure with a nonzero exit status. Library callers can use `ErrResponseContentLength`.

- Single stored HTTP/1 responses can opt in to preserving bytes through EOF on connections declared nonpersistent, retaining Content-Length errors and honoring read and size limits.

- Stored HTTP/2 responses can opt in to capturing DATA and trailers through END_STREAM despite Content-Length errors, with the protocol error and configured limits preserved.

- HTTP/1.1 and HTTP/2 use ASCII IDNA for origin DNS and default TLS verification. The connection hostname stays independent of the HTTP Host and request target.

- WebSocket opening requests use the ASCII IDNA hostname for TLS verification and the default HTTP authority on both supported protocols.

- Absolute HTTP/2 OPTIONS targets without a path or query use the server-wide asterisk target. The CLI request view uses the same target parser as the encoder.

- HTTP/2 request conversion preserves the relative order of regular headers and trailers, including duplicate names interleaved with other fields.

- Classic HTTP/2 CONNECT uses the authority-form request target in the encoder and text views. Successful CONNECT responses delimit DATA by stream completion and preserve received Content-Length values for inspection.

- HTTP/2 frame text conversion uses ordered fields for request lines and status blocks, preserving repeated headers and trailers even when the compatibility map is missing or stale.

- HTTP/1 WebSocket refusal previews preserve chunked body framing errors after delivering the captured bytes.

- DoStream preserves upload source cleanup errors alongside connection or upload failures and reports them through response Body.Close after a successful exchange.

- Live HTTP response bodies close once, cancel pending read controls before cleanup and report local closure after a body-limit failure.

- Live WebSocket refusal bodies report local closure and timeout consistently with streaming HTTP bodies.

- HTTP/2 WebSocket automatic pong timeouts retain the message prefix and the underlying write and cleanup errors.

- HTTP/2 WebSocket closure preserves the peer's close code and reason alongside reply, stream and closing timeout errors.

- WebSocket context operations preserve cancellation and cleanup errors when cancellation coincides with the final message bytes.

- HTTP/1.1 response parsing and exact pipeline validation share chunk-size and extension validation.

- Buffered HTTP/1.1 responses and pipelines detect invalid chunk boundaries promptly while preserving received payload, wire bytes and trailers.

- Buffered HTTP/1.1 and HTTP/2 responses share Content-Length validation. HTTP/1.1 and pipelining accept equivalent repeated lengths while preserving the original header bytes.

- HTTP/2 drops pending stream credit updates when the response side ends, avoiding connection timeouts for updates that are no longer needed.

- Pending HTTP/2 resets release their wait when the peer resets or excludes the stream, preserving the connection for other active streams.

- HTTP/2 queue overflow and stream-local protocol errors stop further uploads on the affected stream while preserving queued response bytes.

- HTTP/2 peer resets stop upload frames on the affected stream without interrupting other streams or discarding a complete response.

- HTTP/2 preserves upload failures alongside response read or writer failures on the same stream.

- HTTP/2 DoFrames reports connection reuse, timing, peer, TLS and proxy metadata on complete and partial responses.

- Proxy URLs and manual proxy settings share endpoint validation and default ports. Both HTTP transports accept bracketed IPv6 proxy hosts and report invalid proxy addresses before dialing.

- HTTP/1 and HTTP/2 share SOCKS5 setup. Internationalized destinations use their ASCII DNS form, and unrepresentable credentials and IPv6 zones are rejected before dialing the proxy.

- HTTP/1 and HTTP/2 share SOCKS4 setup. SOCKS4 resolves IPv4 locally and rejects IPv6 destinations and invalid user IDs before dialing the proxy.

- HTTP and HTTPS proxy setup now shares one deadline across TCP, outer TLS and CONNECT. HTTP/1 and HTTP/2 preserve the proxy error category and cancellation cause when setup is interrupted.

- Successful proxy CONNECT replies preserve all tunnel bytes after the headers regardless of Content-Length or Transfer-Encoding. Refusals retain their status without reading the proxy body.

- HTTP/1 and HTTP/2 serialize CONNECT proxy headers consistently and reject invalid headers, conflicting credentials and unsupported CONNECT body framing before dialing.

- HTTP and HTTPS CONNECT can resolve the origin through the proxy while preserving origin certificate verification and explicit address overrides.

- HTTP/1 and HTTP/2 share typed proxy CONNECT diagnostics. Reports retain the status code, and proxy setup failures stop HTTP/2 stale retries.

- HTTP/1 and HTTP/2 stale-connection handling uses typed socket errors and protocol signals instead of diagnostic text.

- The low-level HTTP/2 client applies response body limits to both DoWithOptions and DoFrames.

- The CLI exposes stored response body limits and identifies limit failures in JSON and XML.

- MaxResponseBodyBytes caps stored HTTP/1, pipeline and HTTP/2 response payloads while preserving the allowed prefix and a typed overflow error.

- The Apache integration fixture exercises verified TLS, ALPN selection, connection reuse and real HTTP/1.1 and HTTP/2 responses.

- HTTP/2 WebSocket sessions attempt Close 1009 and release their socket after a message size violation, retaining the read error and accepted prefix.

- WebSocket dial options can set the incoming message size limit before the session is returned.

- HTTP/2 control timeouts are configurable in Sender.Do and the CLI. Connections are pooled by the effective timeout.

- HTTP/2 control processing bounds contention for the connection writer and control-frame writes, releasing pending streams on timeout.

- HTTP/2 enforces inbound connection and stream flow-control windows, including DATA padding.

- HTTP/2 cancels a saturated stream when a frame would exceed its response queue budget and sends at most one local reset per stream.

- HTTP/2 response queues isolate slow streams, coalesce pending DATA when frame retention is disabled, and report a per-stream error when the pending budget is exhausted.

- HTTP/2 returns per-stream receive credit after response data is consumed. Connection credit is still returned as DATA arrives.

- HTTP/2 GOAWAY processing wakes rejected streams without waiting for their response queues to drain. Accepted streams can continue receiving frames.

- CLI JSON and XML failure reports include the transport operation and the TLS ALPN value after HTTP/2 negotiation fails.

- HTTP/2 negotiation errors expose the selected ALPN value. An incompatible selection returns a protocol error before application I/O.

- HTTP/2 downgrade decisions use recognized protocol errors. Proxy diagnostic text no longer triggers a second request.

- DoStream enforces configured informational-response counts and preserves the original error returned by a Got1xxResponse callback.

- DoRaw distinguishes EOF caused by local shutdown from peer EOF and preserves custom context cancellation causes.

- DoStream reports net.ErrClosed when a local response body close interrupts an HTTP/1.1 or HTTP/2 read.

- With protocol fallback enabled, DoStream can negotiate HTTP/1.1 over TLS before sending an HTTP/2 request body.

- The CLI exposes the optional cleartext Upgrade recovery through `--http2 --retry-h2c-upgrade`.

- `Sender.Do` can opt into a direct cleartext HTTP/2 retry after a legacy Upgrade peer retires the connection before the application stream.
- HTTP/2 fallback honors a peer's HTTP_1_1_REQUIRED signal for safe requests when fallback is enabled.
- A GOAWAY that excludes a stream remains visible when it interrupts that stream's HEADERS write.

- Legacy h2c negotiation accepts bounded informational responses before validating the 101 switch and reading the peer SETTINGS.

- An empty write to an open preloaded buffer preserves its in-memory byte view, including payloads larger than the spill threshold.

- WebSocket streaming reads with a positive decoded message limit now request at most one extra decoded byte to detect overflow.

- HTTP/1 WebSocket reads interrupted by a local close preserve net.ErrClosed when the TLS socket reports EOF.

- HTTP/1 requests to cleartext origins through an HTTPS proxy now isolate pooled tunnels by proxy certificate verification policy.

- HTTP/1 pipelines now enforce a positive MaxRequestBytes on the serialized request as well as the input. Entries expanded beyond the limit fail locally with a validation error.

- HTTP/1 pipelines release the request payload of a canceled queued call before waiting for earlier responses to finish.

- Disk-backed response readers now classify file read failures as I/O errors and preserve the operating-system cause for Read, ReadAt and io.Copy.

- DoStream checks the request context before and after upload source reads. A source that cancels the request during Read can no longer pass its final chunk to the HTTP transport.

- HTTP/2 WebSocket writes recheck cancellation before starting each frame. A streamed upload whose source cancels during Read discards the returned chunk and preserves any simultaneous source error.

- Context-aware WebSocket message reads stop delivering buffered chunks when the destination cancels the operation. The returned count includes bytes accepted by a write already in progress.

- The CLI preserves argument order when mixing data flags in POST bodies and GET queries. Download probes and range requests also discard URL-encoded upload data along with other upload arguments.

- Explicit empty CLI data and zero-byte file uploads select POST and emit Content-Length 0 by default. Method and header overrides also apply to empty payloads.

- The CLI reuses spare request-body capacity when assembling buffered multipart uploads, reducing allocation for large files. The streaming API documentation includes a fixed-length file upload example.

- DoStream accepts StreamMaxResponseBodyBytes to cap payload bytes delivered to a consumer. Exact-size responses retain their trailers. Excess data returns ErrStreamBodyLimit with the accepted prefix.

- A live body read interrupted by its read timer preserves the timeout and any final bytes even if the transport reports EOF during cancellation.

- DoStream supports an optional per-read body timeout for HTTP/1.1 and HTTP/2. Set StreamBodyReadTimeout to abort stalled reads while allowing the consumer to pause between reads.

- When an HTTP/2 origin finishes its response during an upload, an in-flight frame write can finish within the configured write deadline, capped at one additional second. If the peer accepts the frame, the TLS connection stays reusable. Caller cancellation interrupts the write even during this grace period.

- Stored HTTP/2 requests check cancellation before parsing the request. A pre-canceled call preserves both the cancellation sentinel and the caller’s cause, including when the input is empty.

- HTTP/1 connection setup now returns a pre-canceled request’s cause before allocating a per-host pool entry.

- HTTPS transports reject inverted effective TLS version bounds before dialing. HTTP/2 now preserves an explicit nonzero renegotiation setting in the caller’s TLS configuration, as HTTP/1 already did.

- HTTPS transports validate custom CA bundles and load configured client certificate/key pairs before dialing the origin or proxy. The CLI classifies unreadable CA files as local I/O errors.

- Full-file downloads preserve the destination on HTTP 204, 205 and 226 responses. HTTP 200 still supports an empty file.

- CLI downloads check for the presence of Content-Range before accepting a complete file. An empty first field could previously hide a later partial range and replace the destination with a truncated file.

- CLI transaction reports retain the last redirect response and completed hop count when the redirect limit is reached or the next target is invalid.

- CLI redirect following stops with a protocol error if a redirect has multiple Location fields. The ordinary transaction report retains that response.

- WebSocket opening errors retain both sender shutdown and context cancellation when the transport closes during TLS verification.

- The CLI rejects an empty target hostname or an explicit port outside 1–65535 before dialing. Overflowing port numbers previously could silently select the scheme default.

- HTTP/2 batches receive-window updates across short DATA frames and across completed streams. This fixes Tomcat closing a reused connection during consecutive small range responses.

### Timing

- Stored HTTP/1 responses record TTFB when the first status-line byte is available. HTTP/2 records it when the first response header block is observed, including informational responses.

### Added

- `ParseProxyURLChecked` returns a typed validation error. CLI proxy parse failures omit the supplied URL from diagnostics and transaction reports.

- CLI multipart setup errors carry validation or I/O categories in JSON and XML transaction reports.

- `ReadWebSocketMessageToContext` for HTTP/1.1 and `HTTP2WebSocket.ReadMessageToContext` for extended CONNECT support per-message receive cancellation and reports the accepted byte count and cancellation cause.

- The main package exposes `HTTP2TransportSettings` for `Options.HTTP2Settings`. Start with `DefaultHTTP2TransportSettings()` to override individual settings.

- Local Node interoperability tests compare the negotiated cipher on both ends of HTTP/1.1 and HTTP/2 WebSocket sessions under TLS 1.2 and 1.3.

- `Options.DisableStaleRetry` and CLI `--no-stale-retry` let buffered requests use pooling while returning the first stale-connection failure.

- Apache and Tomcat integration tests cover streamed byte ranges and multipart responses over HTTP/1.1 and cleartext HTTP/2. Both origins verify the representation length and empty body on HEAD followed by a full GET. Apache also exercises repeated cookies on conditional responses.

- `Sender.DoRaw` exposes an HTTP/1 response stream with its original framing.
  `Sender.DoStream` accepts a Go HTTP request and returns a live response body.
  `PipelineClient` queues HTTP/1.1 requests and returns results in request order.
- `Sender.DialWebSocket` supports HTTP/1 Upgrade. `Sender.DialHTTP2WebSocket`
  supports extended CONNECT when the HTTP/2 peer advertises it.
- `Response.HeaderValues`, `TrailerValues` and `Cookies` expose repeated fields
  and parsed final cookies. For low-level HTTP/2 frames, use `HeaderValues`
  or the ordered `Fields` slice. The legacy single-value map keeps the last value.
- `ResponseBodyWriter` receives payload bytes during a stored request.
  `BodyWriterBytes` counts bytes the writer reports accepting, including a valid
  partial count on error. `BodyMemLimit` controls disk spilling and
  `OmitHTTP2Raw` skips the reconstructed HTTP/2 response text.
- HTTP/1 stored and pipeline responses have configurable limits for headers,
  chunk-size lines and declared Content-Length. The low-level HTTP/2 frame
  reader exposes separate limits for wire payloads and decoded header lists.
- The CLI supports ordered HTTP/1 pipeline submissions, per-response output,
  and configurable body memory and response header limits.

### Fixed

- Closed and fully consumed in-memory response readers release their backing storage even when the application keeps the reader handle.

- HTTP/1 stored and pipeline responses reject forbidden chunked trailer fields on receipt and preserve the preceding parsed trailers and body for inspection.

- Stored HTTP/2 responses reject forbidden trailer fields and retain preceding headers and payload on the resulting stream error.

- Disk-backed response readers resume at the first unaccepted byte after a short destination write. Concurrent storage and destination errors remain inspectable.

- Copying a memory-backed response snapshot to a writer that reports an invalid count preserves the reader position and returns a short-write error.

- DoStream classifies response header timeouts on HTTP/1.1 and HTTP/2 and retains the underlying transport error.

- DoStream response body reads classify premature EOF as I/O and request deadlines as timeouts while preserving partial data and cancellation causes.

- Active DoStream calls retain both the cancellation and closed-sender errors when shutdown races the transport response.

- WebSocket message streaming over HTTP/1 and HTTP/2 classifies destination failures as I/O errors while retaining the accepted byte count and underlying causes.

- Streamed HTTP/2 WebSocket uploads classify source read failures, preserve session cleanup errors and reuse cleared fragment buffers.

- HTTP/2 WebSocket handshakes advertise and enforce the configured response header list size. A protocol stream error during opening preserves its HTTP/2 code.

- HTTP/2 WebSocket handshakes enforce an explicit informational response count before delivering trace callbacks. Errors returned by those callbacks are available through errors.Is.

- An open HTTP/2 WebSocket session releases unrelated opening context values once the caller discards the handshake response. HTTP trace callbacks remain active.

- An idle HTTP/1 pipeline releases references to completed request contexts while keeping the connection available for reuse.

- Pipeline results preserve caller cancellation during final payload delivery. A complete response retains its known outcome even if other requests on the connection were interrupted.

- HTTP/2 preserves caller cancellation during final payload delivery and returns the complete response when the final frame was processed successfully.

- Buffered HTTP/1 requests preserve the caller’s cancellation cause when a peer completes its response during socket shutdown.

- HTTP/1 WebSocket handshakes classify malformed opening header blocks as protocol errors and preserve the underlying HTTP parser error.

- Stored HTTP/1 responses report a protocol error for forbidden control bytes in header and trailer values, including folded lines. Partial responses retain the consumed wire bytes and preceding valid fields.

- HTTP/1 buffered and pipeline requests honor cancellation between response body writes, including when multiple chunks arrived together. Pipeline shutdown from the writer also stops subsequent delivery.

- Buffered HTTP/2 reads allow a full frame-wait interval after a slow response writer returns. Cancellation by that writer takes effect before the next queued frame is delivered.

- Segmented downloads start at most one worker per available range and report that concurrency. A validated one-byte range probe for a one-byte resource supplies the complete download.

- Disk-backed response readers verify the opened file's identity. Cleanup reports an I/O error and leaves a detected replacement in place.

- HTTP/1 response writers receive slices bounded to the payload. In-memory buffer views and reader snapshots also bound slice capacity, so appending to an earlier view cannot overwrite later response bytes.

- WebSocket message streaming on HTTP/1.1 and HTTP/2 bounds destination slice capacity to the delivered payload and reuses cleared scratch buffers across reads.

- Closing an HTTP/1 pipeline from its response body writer releases the connection and queue without waiting on that writer. The active request retains its response and writer result. Shutdown can also proceed from a TLS verification callback before a request is written.

- When a stored HTTP/2 body cannot be reopened, the partial text capture retains the informational and final response headers and reports the storage error.

- HTTP/2 text formatting flushes the available prefix after an interrupted body read and preserves both the read error and any final write error.

- HTTP/2 surfaces a nonzero peer GOAWAY error immediately, including when the peer closes the socket or supplies debug text that resembles a stale connection.

- Direct calls to `pkg/client.Client.DoStream` return a validation error for a nil request or invalid target and reject unsupported protocols before connecting. Rejected uploads are closed and their cleanup errors are retained.

- Canceling a structured streaming upload closes its source to unblock a pending read, including on HTTP/1.1. Custom upload sources must support concurrent read and close.

- Interactive response headers and verbose traffic lines filter terminal control characters. Plain file and pipe output preserves captured header bytes.

- CLI pipeline mode honors `--reject-raw-normalization` during both file
  preparation and pipeline serialization. An entry requiring a rewrite
  receives a validation error before it reaches the server.

- HTTP/1 retains completed informational responses, trailers and received
  prefixes when a response ends early. An unterminated line now fails when
  its byte budget is exhausted even if the socket stays open.
- Repeated HTTP/2 Set-Cookie fields retain their order across CONTINUATION
  frames. Recoverable stream errors identify the affected stream and allow
  concurrent responses to finish.
- HTTP/1 WebSocket opening handles informational responses before the upgrade
  or refusal. Interrupted opening reads retain the incomplete-response marker
  and underlying cause. Refusal bodies can be streamed.
- Buffer readers keep their opening range through later appends, reset and
  owner cleanup. Premature EOF in the backing file is reported as a truncated
  read with its available prefix. CLI JSON and XML reports preserve that
  prefix and flag the storage read failure. Opening a reader on a spill file no longer forces a disk sync.
- HTTP/2 WebSocket reads now report abnormal closure when a control frame
  between message fragments ends before its declared payload arrives. Streaming
  text reads retain a simultaneous transport failure during UTF-8 validation.

- The HTTP/1 idle pool clears references when a socket is checked out or
  explicitly removed. Its periodic cleanup also releases unused destination
  keys and retains pools with active requests or capacity waiters.

- HTTP/2 transport shutdown by route again recognizes direct and proxy route
  keys. An exact pool key closes a single configuration. Other checkouts can
  proceed while the selected sockets close.

- HTTP/2 idle retirement uses application activity. Peer control frames no
  longer extend the five-minute idle lifetime. Applications can suppress
  background health probes with `Options.DisableHTTP2HealthPing`.

- An HTTP/2 stream window overflow resets the affected stream and preserves
  sibling streams. Connection window errors retain their HTTP/2 error code.

- Invalid opening HTTP/2 SETTINGS retain the protocol error category and
  connection error code. Oversized frames preserve both FRAME_SIZE_ERROR
  and the frame-size sentinel.

- HTTP/2 setup deadlines during pooled dial waits and initial SETTINGS reads
  report the timeout category. Explicit cancellation retains the caller's
  cause and stays distinguishable from deadline expiry.

- Origin TLS preserves explicit ALPN offers, including an empty list.
  HTTP/1 checks the negotiated protocol before sending a request. Incompatible
  selections report the origin address across buffered, streaming and
  WebSocket APIs.

- Closing the sender from a streaming upload returns a shutdown error even
  when response headers arrive during cancellation.

- HTTP/1 WebSocket readers preserve abnormal closure when the transport
  delivers a non-final fragment and EOF in one read. A complete message
  arriving with a transport error remains readable before the error is reported.

- CLI remote-name output uses the requested URL for the local filename
  when following redirects, including for JSON and XML reports.

- Multipart file uploads preserve semicolons in paths and parameters in
  explicit content types. Invalid header metadata returns a validation error
  before a request is sent.

- CLI redirects strip credential trailers when the destination origin changes.
  Body-preserving redirects retain other trailers and their repeated values.

### Verification

The local NGINX fixture checks TLS 1.2 and 1.3, ordered pipelining, WS/WSS,
and two same-name cookies on full and streamed range responses. The disk-backed
case also verifies the complete payload digest after the response owner closes.
The Linux resource test checks payload digests and cleanup across concurrent
disk-backed responses and repeated WS-over-TLS sessions using HTTP/1 Upgrade
and HTTP/2 extended CONNECT. See the [API reference](docs/API.md) and
[verification plan](docs/HTTP1_PLAN.md).

## [1.0.0] - 2026-06-26

First public release of **go-rawhttp** — a raw, socket-level HTTP client library
for Go (HTTP/1.1 and HTTP/2) plus a curl-compatible command-line client.

### Library

- **Raw HTTP/1.1 and HTTP/2.** Requests are written in familiar HTTP/1.1 text
  form and carried over either protocol. HTTP/2 supports true stream
  multiplexing, HPACK, flow control, and H2C (cleartext upgrade).
- **Connection pooling / Keep-Alive** with per-host idle pools, LIFO reuse,
  stale-connection detection with transparent retry on a fresh connection, and
  pool observability (`PoolStats`, per-host stats).
- **Upstream proxies** for both protocols — HTTP, HTTPS (CONNECT tunnel), SOCKS4,
  and SOCKS5 — with authentication, proxy-aware connection pooling, and a
  `ParseProxyURL` helper.
- **Full TLS control**: custom `tls.Config` passthrough, min/max TLS version,
  cipher-suite selection, SNI override / disable, custom CA roots, and mutual TLS
  (client certificates via PEM bytes or file paths).
- **Structured errors** classified by phase (DNS, connection, TLS, timeout,
  protocol, I/O) with operation context for smart retries.
- **Timing metrics**: DNS, TCP, TLS handshake, TTFB, and total time.
- **Memory-efficient bodies**: kept in memory up to a limit, then spilled to disk.

### CLI (`cmd/rawhttp`)

- **curl-compatible flags** (`-X -H -d --data-binary -F -A -e -b -u -G -I -L
  -o -O -s -v -i -k -m -x -w --http1.1 --http2 --resolve --cert --key --cacert`)
  plus raw-HTTP extras: `--raw-request`, `--sni`/`--disable-sni`,
  `--connect-ip`/`--connect-to`, `--reuse`, `--tls-min`/`--tls-max`, `--timings`.
- **Binary-safe request bodies** via `--data-hex` / `--data-base64` (both accept
  `@file`), the reliable way to send bodies containing NUL or other binary bytes.
- **Multi-connection download manager** (`--download` / `-j`): segmented range
  downloads with a live progress bar and automatic single-stream fallback.
- **Beautify + syntax highlighting + color**, on by default for a terminal:
  headers and structured fields colorized; bodies pretty-printed and highlighted
  by content type (JSON/XML/HTML/JS/CSS, including embedded `<script>`/`<style>`);
  `gzip`/`deflate`/`br` decompressed; binary/image bodies summarized. Output to a
  pipe or file stays raw.
- **Structured reports**: `--json` / `--xml` emit the whole transaction (request,
  response, connection, TLS, proxy, timing, and any error) as one document;
  `--html` writes a self-contained, highlighted report with copy buttons.
