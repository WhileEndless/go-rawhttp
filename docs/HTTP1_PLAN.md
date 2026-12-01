# HTTP/1 verification plan

| Area | Acceptance check | Coverage |
| --- | --- | --- |
| Request bytes | Compare bytes received on a TCP connection with the caller’s input. Exercise the public sender and CLI separately. | Library wire tests and CLI request tests |
| Pipeline | Read multiple requests before sending the first response. Check response order and the outcome reported after an interruption. With exact requests required, check that an entry requiring reserialization is rejected and other eligible entries can proceed. | Pipeline and CLI tests |
| Response framing | Deliver interim responses, repeated fields, chunks and trailers across different read boundaries. Check partial data and the error returned on premature EOF. | HTTP/1 and streaming tests |
| TLS and connection reuse | Exercise version limits, certificate verification, cancellation and reuse across different connection settings. | TLS and transport tests |
| Response field values | Check that embedded control bytes produce a protocol error while raw capture preserves those bytes. Preserve tabs and non-ASCII octets in preceding fields. | TestHTTP1ResponseHeaderValueBytes |
| Timing | Delay the remainder of an HTTP/1 status line or the final HTTP/2 response after a 103. Check TTFB and total time independently. | TestTTFBExcludesDelayedResponseCompletion |
| Large responses | Check content integrity, reader lifetime and spill-file cleanup after closing responses. | Buffer and resource tests |
| Length mismatch capture | Compare exact HTTP/1 payload and wire capture after peer EOF, a byte limit and a read timeout. Verify declared boundaries for persistent and pipelined responses. | HTTP/1 wire tests |
| CLI length mismatch capture | Verify TLS HTTP/1 and HTTP/2 exact disk-spilled bytes in file output and JSON/XML reports, with a nonzero process exit and a typed length diagnostic. | TestCLICaptureMismatchedBody |

## Protocol audit

| Area | Evidence | Status |
| --- | --- | --- |
| HTTP/1 request bytes and response boundaries | `TestHTTP1RequestAtPeer`, `TestHTTP1MismatchedBodyCaptureBoundaries`, and the NGINX wire and pipeline checks | Covered by local fixtures |
| HTTP/2 request fields and response isolation | `TestHTTP2OrderedRequestFieldsOnWire`, `TestHTTP2CaptureMismatchedBodyOnWire`, `TestHTTP2ConcurrentCookieIsolation` | Covered by local fixtures |
| TLS, multipart, and concurrent transports | `TestCipherSuitePolicyAtPeer`, `TestCloseEarlyMultipartResponse`, `TestSharedSenderMixedProtocols` | Covered by local fixtures |
| A peer close left the dedicated HTTP/2 connection open | `TestHTTP2WebSocketCloseStreamResult` checks socket retirement, close code and reason, and cleanup errors | Fixed |
| Canceling a receive during the close reply could wait for the separate shutdown timer | `TestHTTP2WebSocketPeerCloseHonorsReceiveCancellation` withholds upload completion and checks the caller's cause | Fixed |
| Closing a session could leave its close-frame writer waiting for upload completion | `TestHTTP2WebSocketCloseReleasesUploadCompletionWait` closes the session before the transport reports completion | Fixed |
| IIS HTTP/1.1 and HTTP/2 | `TestIISStaticOriginRanges` requires an HTTPS IIS fixture that serves the repository's range file | Verification pending |

## Running the checks

Run `make test` for the library and CLI modules. Run `make test-record` for the
recorded verification suite. To exercise the NGINX scenarios with Docker
Compose, run `bash tests/nginx/verify.sh`. The fixture covers HTTP/1.0
close-delimited responses, TLS versions, proxy buffering and pipelining.
For both HTTP/1.1 and HTTP/2, a TLS response with repeated cookies is
validated in memory, on disk and through a streamed range. The disk case
checks file cleanup and reads the entire response through a reader opened
before the response was closed.

The Node TLS fixture exercises HTTP/1.1 WebSocket Upgrade and HTTP/2 extended CONNECT on the same port. For default TLS, forced TLS 1.2 and forced TLS 1.3, compare the cipher reported by the peer with the authenticated client state and check binary echoes. A disjoint TLS 1.2 offer must fail before extended CONNECT. Run with `RAWHTTP_TEST_NODE=1`.

## Platform coverage

Runtime verification covers Linux/amd64 with the race detector and Linux/386
with CGO disabled. Both run the library and CLI tests, including local Node
and Python integration. The root library suite also runs on Go 1.24.6
with the race detector on Linux/amd64. The separate CLI module declares
Go 1.25.0 as its minimum. The library and CLI have also been
cross-compiled for Windows/amd64 and macOS/arm64. Native execution of the
suite on those two platforms remains open.

## HTTP/2 regression coverage

`TestHTTP2CaptureMismatchedBodyOnWire` withholds later DATA until the body
writer receives the first overlong frame. It checks later DATA and trailing
HEADERS, the original Content-Length, and exact payload on disk and in the
writer. The length tests also cover invalid fields, short payloads, and
capture interrupted by a configured body limit.

`TestHTTPInternationalizedTLSIdentity` exercises the raw and structured
request paths over HTTP/1.1 and HTTP/2 with a trusted ASCII-IDNA certificate.
It checks SNI, the caller's HTTP Host, the encoded path and query.
`TestConnectTriesSecondAddress` also verifies direct DNS resolution through
a local resolver that answers only for the ASCII form of the test hostname.

`TestFramesToTextOrderedFields` verifies that ordered HTTP/2 frames produce
the correct request line and status blocks, with both cookies, both trailers
and the original body. The test also supplies a conflicting compatibility map.

`TestHTTP2Cleartext` observes the h2c upgrade probe and the application request
independently because the server handles them on separate streams.

`TestHTTP2OrderedRequestFieldsOnWire` decodes outgoing HEADERS on a local
HTTP/2 peer. It checks interleaved duplicate names, folded values, credential
indexing flags, connection-specific filtering, ordered trailers and exact DATA.

`TestHTTP2OptionsTargets` uses live HTTP/2 over TLS to distinguish the
server-wide asterisk target from an explicit root path, an empty query marker,
a query value and an encoded path. The CLI test checks the corresponding view.

`TestConnectAuthorityForm` checks the exact pseudo-fields for classic CONNECT.
`TestHTTP2ConnectAuthorityForm` checks that a TLS HTTP/2 fixture receives the
IPv6 authority and returns its refusal body. The response-length tests check
DATA framing on success and invalid Content-Length rejection on refusal.

## WebSocket regression coverage

`TestHTTP1WebSocketStreamUpload` checks exact binary echoes with compression
enabled and disabled, empty messages, and session reuse after early source
failures. `TestHTTP1WebSocketStreamUploadAbort` verifies that a source
failure or cancellation leaves the peer's message unfinished and that bytes
returned by the canceled read stay out of the message.
`TestHTTP1WebSocketStreamUploadBlockedPeer` keeps the peer from reading
and verifies that the upload deadline interrupts the network write.

The text upload cases in `TestHTTP2WebSocketSession` use both HTTP versions
over TLS. They verify a rune split at the scratch buffer boundary, one-byte
source reads, a literal replacement character, and preservation of the valid
wire prefix when the source then returns invalid UTF-8 and an error.

The buffered receive cases use a local HTTP/2 peer and verify exact binary
prefixes when a continuation frame is truncated or exceeds the read limit.
`TestBufferedWebSocketReceiveCancellation` cancels between fragments and
checks the preserved prefix, cancellation cause and terminal read state.

The invalid incoming text cases in `TestHTTP2WebSocketSession` verify the
accepted prefix, protocol category, UTF-8 cause and peer-observed 1007 close
frame on both WebSocket transports over TLS.
`TestInvalidWebSocketTextBlockedCloseReply` verifies that a stalled close
write retains both the UTF-8 error and the deadline.

The invalid frame cases in `TestHTTP2WebSocketSession` verify parser causes
and exact close codes for a reserved opcode, a masked continuation, invalid
length bits and an invalid UTF-8 close reason. They also check the retained
binary prefix and that subsequent writes report a closed session.

The internationalized URL test in `TestHTTP2WebSocketSession` verifies both
HTTP/1.1 Upgrade and HTTP/2 extended CONNECT over TLS. A self-signed certificate
for the ASCII IDNA name is placed in the trusted roots. The peer reports the
received authority, SNI, escaped target and empty query marker.

For HTTP/1 Upgrade, `TestWebSocketMalformedOpeningHeaders` checks parser error classification for informational, upgrade and refusal header blocks with both refusal body modes.

`TestWebSocketChunkedRefusalFraming` compares preview and live refusal bodies.
It checks the exact payload prefix, completed trailers, a missing chunk
terminator and an invalid chunk size. It also verifies that the refusal
response retains the opening request headers.

For HTTP/2 extended CONNECT, `TestFragmentedMessageWithTruncatedControl`
covers an interruption between binary message fragments. For Ping, Pong and
Close separately, it checks the exact bytes delivered, the reported count,
close code 1006 and the error returned on a subsequent read.

The HTTP/1 and HTTP/2 final-payload cancellation tests cancel from the response writer as it accepts the final byte and check the response, cause and accepted byte count.

`TestPipelineCancelOnFinalPayload` cancels a three-request batch after the first complete payload and verifies the separate outcomes for its complete, sent and queued requests.

`TestIdlePipelineReleasesRequestContext` waits for collection of a completed request context value while the pipeline remains open and idle.

The HTTP/2 WebSocket informational limit cases cover traced and untraced opens, exact and exceeded limits, defaults, and caller callback errors.

The HTTP/2 WebSocket session test verifies that opening context values can be collected with the stream still open and that refusal trailers remain readable after EOF.

`TestHTTP2WebSocketHeaderListLimit` inspects the advertised SETTINGS and sends a compressed response header block at the decoded size limit and one byte over it.

`TestWriteBinaryFromLiveSource` checks the no-progress threshold, successful reuse after a source fails before sending, and error preservation when a fragmented upload and socket cleanup both fail. Run `go test ./pkg/client -run "^$" -bench BenchmarkWriteBinaryFrom -benchmem` to measure upload allocations.

`TestWebSocketMessageDestination` and `TestReadMessageToConcurrentFailures` verify destination error classification, partial counts and invalid writer counts on the two WebSocket APIs.

`TestStreamShortBody` and `TestStreamBodyDeadlineAfterPrefix` exercise HTTP/1.1 and HTTP/2 response body interruption, checking prefix bytes, error categories and causes.

`TestStreamResponseHeaderTimeout` withholds response headers on both protocols and checks the timeout category, caller context and server-side cancellation.

`TestSnapshotWriterCounts` checks the count, underlying write error and remaining response bytes after a destination accepts a prefix or returns an invalid count. It covers both storage modes. TestSpillCopyInterruptedAfterPrefix checks a truncated file and a failing destination in the same copy.

`TestResponseRejectsInvalidTrailerFields` checks that forbidden HTTP/2 trailer fields reset the affected stream and preserve preceding headers and payload.

`TestHTTP1ForbiddenTrailerClosesConnection` withholds the trailer terminator and checks immediate protocol rejection, raw capture and socket closure for stored and pipelined responses.

`TestMemorySnapshotReleasesBacking` checks collection of a released response after reader closure, sequential reads and direct copying. `TestCloseMemorySnapshotDuringCopy` checks the accepted count when closure overlaps a partial destination write.

## Mixed-protocol concurrency

`TestSharedSenderMixedProtocols` holds twelve HTTP/1.1 and twelve HTTP/2
requests open on the same TLS server, using one sender. It cancels one
HTTP/2 request and exchanges distinct text and binary messages over HTTP/1
Upgrade and HTTP/2 extended CONNECT while the other requests are pending. Each surviving request must receive its own path and
the expected protocol version.


`TestIdlePoolSweep` checks socket expiry and per-destination statistics.
`TestPoolSweepConcurrentCheckout` sweeps while eight workers acquire and
release slots under a two-connection limit.

For the HTTP/2 pool, `TestCloseConnectionByRouteOrPoolKey` verifies the scope
of direct-route, proxy-route and exact-key shutdown. A separate blocked-socket
test checks that pool access proceeds before the selected socket finishes
closing.


HTTP/2 idle-retirement tests cover a recent peer frame, an active stream,
a pending stream allocation and the release of the last stream. A TLS server
checks that alternating idle-PING preferences reuse their respective sockets.

`TestFlowControlErrorScope` checks stream reset, sibling credit and the
connection shutdown code at the HTTP/2 window limit.

`TestHTTP2InitialPeerSettingsError` checks the public error category, the
typed connection error and the GOAWAY code observed by a local TCP peer.

HTTP/2 setup tests cover the error category for a waiting pool caller and
a stalled SETTINGS exchange. `TestHTTP2HandshakeCancelCause` checks
that explicit cancellation retains the caller-supplied cause.

`TestOriginALPNOffer` compares HTTP/1 and HTTP/2 offers with the protocol
list captured in the server's TLS ClientHello callback and checks whether
the application handler received a request.

`TestTLSNegotiationStopsBeforeApplicationBytes` reads from the server side
of the TLS connection after an incompatible selection. It checks EOF with
zero application bytes and verifies the diagnostic address for both
structured streaming protocols and both WebSocket opening methods.

`TestReaderReportsShortenedSpill` verifies sequential and offset reads
after partial and complete truncation of a disk-backed response buffer.

`TestOutputAndReportAfterShortSpill` compares file output and the transaction
report with the available bytes, including an interrupted gzip header.

`TestWebSocketPayloadWithTransportError` delivers a 64 KiB payload with EOF or a reset
in the same transport read. It checks a complete message, a missing
continuation and a truncated final frame against the received bytes and
the terminal error.

Independent Node.js HTTP/1.1 and HTTP/2 servers parse URL-encoded and
multipart form uploads in `TestNodeFormUploads`. The receiver checks
repeated and empty fields, Unicode, file name, byte count and SHA-256
against the client fixture. Run with `RAWHTTP_TEST_NODE=1`.
`TestHTTP1LengthMismatchOnClosedConnection` compares parsed output with
raw capture when a local TCP peer declares either too few or too many bytes.
`TestRemoteNameUsesRequestedURL` verifies that redirects cannot change the
output filename for body, JSON or XML output.

The CLI multipart receiver verifies the selected file against a distinct
file sharing its path prefix, including a semicolon in the filename and a
parameterized media type. It also checks multiline field data and a quoted
Unicode field name on HTTP/1.1 and HTTP/2.

Redirect tests compare same-origin and cross-origin trailer handling. A TLS
origin and an independent cleartext receiver exercise 308 through the CLI,
including the request body and a non-sensitive trailing field.

The CLI checks control-character handling in interactive headers and verifies byte preservation in plain capture output with a disk-backed response head.

Set RAWHTTP_TEST_PYTHON=1 to exercise the Python standard library HTTP/1.0
static server. The test reuses one sender for binary downloads, HEAD and a
conditional GET returning 304, then checks a second complete download.

Streaming cancellation tests leave an upload pipe open without producing data.
They wait for the first read, cancel the request or close the sender, and
check for the corresponding cause and exactly one source close on HTTP/1.1 and HTTP/2. The shared sender
test cancels one buffered request per protocol and waits for both server
handlers to observe cancellation before exercising both WebSocket sessions
and releasing the other 22 requests.

Direct streaming client tests cover a nil request, missing URL, relative
target, empty host, unsupported scheme and unknown protocol. They check
validation errors, connection lookup count and rejected upload ownership.

Run `bash tests/origins/verify.sh` with Docker Compose to exercise Apache
HTTP Server and Apache Tomcat on loopback. Each serves the same static file.
On HTTP/1.1 and cleartext HTTP/2, the streaming client checks a complete download, first-byte,
interior and suffix ranges, and two disjoint ranges. The multi-range test
parses the boundary from Content-Type and checks both part headers,
payloads and the final boundary against the source file.

Apache also returns two Set-Cookie fields on 200 and conditional 304.
The buffered API checks field order, parsed cookies, the representation
on 200, and an empty body on 304. A separate legacy h2c Upgrade case
checks the protocol error and absence of an application response if Apache
retires the connection with NO_ERROR and LastStreamID 1. In that case the
test explicitly makes a new GET using direct h2c on the same Sender and
compares the complete file. Tomcat's Upgrade case requires the
complete file on HTTP/2.

Pooled HTTP/1 retry tests count how often a server receives a GET after it
closes the reused connection before replying. The CLI repeats the check on
a redirected request. HTTP/2 tests compare clean GOAWAY with PROTOCOL_ERROR
and ENHANCE_YOUR_CALM, checking request count, response and typed error with
stale-looking debug data.

HTTP/2 capture tests truncate a spilled body after delivery to the application
writer. They compare the complete delivered bytes, both captured cookie fields,
the remaining payload prefix and the reported incomplete response. Formatter
tests cover interrupted sources with and without trailers and a failing flush.

The Linux HTTP/2 spill-loss check also unlinks the temporary file before
formatting. It verifies the 103 and final headers, repeated cookies, parsed
trailers, empty formatted body and completed application-writer byte count.

Pipeline shutdown tests let the peer receive two GET requests and send
both responses together while a third request waits for admission to the
connection. The first response writer closes the pipeline and either
accepts its whole payload or returns a partial write with an error. The
test checks the result, body ownership and uncertainty for each request.

A TLS verifier also waits for pipeline closure before returning. The
verification test checks the callback result, the pre-write closure error,
and zero HTTP requests at the server.

WebSocket streaming checks cover destination slice length and capacity at
the decoded limit. After a compressed message the tests check the next
message or the terminal error for the session API. Run
`go test ./pkg/client -run '^$' -bench BenchmarkWebSocketMessageCopy -benchmem`
to measure copy allocations independently of transport and compression.

HTTP/1 writer tests check payload length and capacity for fixed, chunked
and close-delimited responses, including an empty body and a 65,540-byte
body. The buffer snapshot test appends data after opening a view and a
reader, then checks both the stored suffix and the writer's visible extent.

The spill replacement test opens a reader, moves the original temporary file
and writes a second file at its former path. It checks the new reader error,
the existing reader's original bytes and the replacement contents after Close.

CLI download tests request 128 workers for a single segment and verify the
reported concurrency, conditional range request and saved bytes. For HTTP/1.1
and HTTP/2, a one-byte representation arrives in a single 206 probe. Worker
count arithmetic also covers a partial final segment and 64-bit size limits.

An HTTP/2 TLS server sends a prefix and waits while the response writer
takes longer than ReadTimeout. The test verifies the remaining 128 KiB
plus four bytes in both the destination and a spilled response. A separate
queued-frame test cancels in the writer and checks accepted bytes and
the stream reset observed on the wire.

An HTTP/1 peer sends two chunks and the terminator in one socket write.
Canceling in the first body write is tested with Sender.Do and the pipeline,
as is closing the pipeline from that callback. The checks compare the
stored body, accepted byte count, partial status and termination cause.

The HTTP/2 header budget regression exercises the public Sender settings across
connection reuse. Build the basic, advanced and pooling example files individually
with `go build` because their build tags exclude them from ordinary package tests.

The Apache and Tomcat prior-knowledge tests fetch three consecutive byte ranges
on the same HTTP/2 connection with stale retries disabled. Both the payload
and the transport connection ID are checked on each response.

A local HTTP/2 TLS peer waits for two requests on the same connection before
sending 155035 and 138003 binary bytes. Each stream advertises a 1021-byte
receive window. The regression checks both live writer digests, reads both
spilled bodies back byte for byte and compares client and peer connection
metadata with the initial request.

Cleartext and TLS extended CONNECT tests cancel a receive after two binary bytes
reach its writer and verify the count and the cause on the terminal read.

HTTP/1.1 Upgrade tests repeat the receive cancellation over ws and wss. A
pre-canceled receive leaves the first message available, and canceling after
that message completes leaves the second message readable. Cancellation after
the first fragment preserves its two bytes and the peer observes socket closure.

The multipart interruption test confirms a binary file prefix at the TLS origin
before the producer closes the pipe with an error. HTTP/1.1 and HTTP/2 must
report the source cause and terminate the unfinished part. CLI form preflight
tests check JSON and XML failure categories and count requests at the origin.

The early multipart refusal regression uses HTTP/1.1 full duplex and HTTP/2
over TLS. The origin reads a binary file prefix and flushes 413 while both
directions remain open. Closing the live response releases the upload pipe
exactly once while the parent context remains active.

The basic GET, verified HTTPS POST and pipeline examples run against local
servers. The POST example uses a UTF-8 payload, calculates its byte length
and copies a disk-backed response through its reader. Compile other
build-tagged examples individually to verify public API compatibility.

CLI proxy-configuration regressions check invalid URLs with credentials in JSON
and XML reports. The origin counts requests to verify rejection before dispatch.

Two local origins exercise redirect selection. HTTP/1.1 and HTTP/2 return
repeated Location fields to normal requests and download probes. The second
origin counts requests, and the transaction report is checked for the original
redirect and protocol error. A separate successful redirect preserves a comma
in its query and drops authorization and cookie fields on the origin change.

Redirect-chain tests follow one hop, then stop on a hop limit, invalid URL
escape or out-of-range port. JSON and XML retain the last request, response
body, status and completed hop count alongside the original exit code.

HTTP/1.1 and HTTP/2 download tests return 200 with an empty Content-Range
followed by a partial range. They verify a separate full GET and compare the
destination bytes on both recovery and rejection. Validator tests cover
duplicate ETags on the probe and on a subsequent segment.

Full-file download tests on HTTP/1.1 and HTTP/2 distinguish an empty 200 from
204, 205 and 226 after an unsatisfied range probe. Each case checks the exit
code and the final bytes of a pre-existing destination file.

Invalid CA, incomplete or mismatched client identity, and missing file tests exercise stored requests, streamed requests and WebSocket
opens on HTTP/1.1 and HTTP/2. A TCP listener checks that no connection reached
its accept queue. CLI tests distinguish missing files from invalid PEM data.

TLS version tests cover conflicting options, conflicts across option sources,
and valid overrides. For valid overrides the origin reports the negotiated
TLS version and HTTP protocol in its response body.

TLS pool tests alternate allowed and rejected cipher policies and replace a
custom CA entry between completed calls. They compare the client's connection
ID with the origin's observed peer socket, check reuse on restoring the previous
policy and count application requests during rejected handshakes.

Pre-canceled requests to 64 distinct HTTP/1 targets must leave the pool empty.
A separate capacity-one test holds a real connection, expires a waiting request
and verifies reuse by connection ID and the remote address seen at the origin.

The HTTP/2 cancellation test warms a TLS connection, submits a valid request
and an empty input with a canceled context, then checks the stream count,
caller-provided cause, connection ID and origin-observed socket on reuse.

A pipe test observes a partially delivered write during early HTTP/2 response
completion. It checks the write deadline and reads the remaining byte. A TLS
origin returns 413 during a larger upload and serves a subsequent request
on the pooled connection.

A second pipe test leaves the peer stopped after the first byte, delivers
a completed 413 response, then cancels the caller context during write grace.
It checks the socket deadline is interrupted and both cancellation causes
are observable when the exchange returns. With no caller cancellation and no
configured write timeout, a separate pipe test waits for the actual socket
write to expire while the peer holds the connection open.

The live body timeout test negotiates HTTP/1.1 and HTTP/2 over TLS. The peer
returns two Set-Cookie fields and a prefix, then stalls. The client waits longer
than its read budget before consuming the prefix, observes the timeout on the
next Read and checks that the peer sees cancellation.

Live response byte budgets are checked with binary bodies over HTTP/1.1 and
HTTP/2. Cases cover an exact fit with trailers, a truncated declared length,
and one excess byte with and without a declared length. A still-open origin
observes cancellation on overflow. A separate origin holding the response open
at exactly the limit exercises the per-read timeout at that boundary.
A deterministic reader returns bytes and EOF after the read timer cancels the
exchange. The caller must receive those bytes and the incomplete timeout error.

The Node form receiver reports Content-Length and Transfer-Encoding. The
fixed-length case streams a regular file through a section reader, with a
Unicode filename, a second empty file under the same key, and ordered text
fields. The origin checks names, sizes, order and SHA-256 digests. The pipe
case checks chunked HTTP/1.1 and HTTP/2 without transfer coding.
The CLI allocation benchmark for the complete upload request is
BenchmarkBuildRequestMultipartFile.

The CLI empty upload test checks the method, URI, media type, Content-Length
and payload at HTTP/1.1 and HTTP/2 TLS origins for omitted data, explicit zero
bytes, a zero-byte file, method and header overrides, GET query mode and a
named field with an empty value.

The mixed CLI data test compares the complete POST body and GET query at both
TLS origins, including repeated field names and an empty argument between
different encodings. The download probe test checks that a URL-encoded upload
option leaves the dedicated download GET without an upload body.

WebSocket receive cancellation is checked with pending and already-buffered
continuations over ws and wss. An HTTP/2 session reads a 128 KiB message with
a destination that cancels on its first write. The tests compare accepted
bytes and callback count, and cover concurrent source and cancellation errors.

The open-session context lifetime check observes a weak reference after the
handshake response goes out of scope. It waits separately for the HTTP trace
notification and uses a one-second connection timeout within the collection
window.

The HTTP/2 WebSocket upload cancellation test decodes the accepted binary
fragment and checks for extra frame bytes after a source cancels inside
Read. It covers a final chunk, a nonfinal chunk and a simultaneous source
error. Only the earlier complete fragment counts toward sent bytes.
Cleartext and TLS extended CONNECT origins acknowledge receipt of the first
fragment before the source cancels, then count all remaining request bytes
through transport shutdown.

The live HTTP upload cancellation test sends a binary prefix to a TLS origin
before canceling from inside the final source Read. HTTP/1.1 and HTTP/2
origins check the actual received prefix for known and unknown lengths.

A closed spill reader is exercised through Read, ReadAt and io.Copy.
Each operation must report zero bytes, the I/O category and os.ErrClosed.
A second reader of the same stored response must still return its contents.

The response spill failure test restores the temp directory and sends a second
request through the same Sender. Server-observed sockets and client connection
IDs verify a new HTTP/1.1 connection and HTTP/2 connection reuse. The second
payload must spill successfully and read back byte for byte. The pipeline
case sends both requests before inducing the first response's storage failure
and verifies that the second result reports ErrOutcomeUnknown.

A capacity-one pipeline holds the first response open while a queued
1 MiB upload is canceled. The test checks the retained request slice,
the caller’s cancellation cause, the requests observed at the origin,
and reuse of the same connection after releasing the first response.

For MaxRequestBytes, a local TCP origin checks the bytes of a reserialized
request and a following origin-form request. Cases cover an unlimited budget,
an exact fit and a budget one byte below the serialized length. The last
case must report a local validation error and send only the following request.

On a shared HTTP/2 TLS connection, one response writer accepts two bytes and
returns a local I/O error. The origin holds a second response open until it
observes cancellation of the failed stream. The client then checks all 512 KiB
and both trailer values from the surviving stream, both ordered Set-Cookie
fields from each stream, the connection ID and the origin's peer address.

Apache and Tomcat each serve a HEAD followed by a GET to the same streaming
client on HTTP/1.1 and cleartext HTTP/2. Check that HEAD reports the fixture
length and yields EOF without data, then compare the entire GET body with the fixture.

For a cleartext origin behind a local HTTPS proxy, alternate InsecureTLS
from true to false and back on one Sender. The middle call must report a
certificate verification failure. The final call must reuse the original
tunnel. Count one CONNECT at the proxy and two GETs at the origin.

Close the caller-owned WebSocket after its reader delivers the first two
bytes of an unfinished binary message. On both cleartext and TLS sessions,
the streaming read must preserve those bytes and report net.ErrClosed. Run
this for HTTP/1.1 Upgrade and HTTP/2 extended CONNECT.

For text and binary WebSocket messages, count decoded bytes consumed at
limits around the 32 KiB copy buffer boundary, at an exact fit and at
MaxInt64. With HTTP/1 permessage-deflate, accept one byte of a 256 KiB
message, check the limit error and read the following text message.

Open two independent readers on a 160 KiB spilled payload. While one
reader is blocked copying to a pipe after its first byte, close that reader,
release the store and close the pipe reader. Check the one-byte count and
pipe error, then copy and compare the full payload from the second reader.

With a verified local TLS server, deliver a 256 KiB binary response to a
writer that starts returning a short count after 70 KiB plus one byte. Run
HTTP/1.1 and HTTP/2 with a 1 KiB body memory threshold. Check that
BodyWriterBytes counts the accepted prefix, BodyBytes counts the offered
prefix stored on disk, and Raw preserves that stored prefix. Check the I/O
category, io.ErrShortWrite and ErrIncomplete.

For legacy h2c negotiation, feed 103 replies before 101 and verify that
the following HTTP/2 SETTINGS frame remains readable. Check the default
and configured interim-response limits, final refusal and invalid Upgrade.
Use RAWHTTP_ORIGIN_TEST_COUNT to repeat the Apache and Tomcat suite.
In a 30-run container check, Apache served stream 3 on nine Upgrade
connections and sent NO_ERROR with LastStreamID 1 on 21. All 21 direct
h2c recovery reads returned the full file. Tomcat served stream 3 in all
30 runs. Explicit Apache KeepAlive and KeepAliveTimeout settings did
not eliminate the early GOAWAY in separate runs.

The Apache and Tomcat containers also test the optional one-call legacy
Upgrade recovery. A loopback peer checks strict and opt-in behavior for
a GOAWAY that excludes the application stream and for HTTP_1_1_REQUIRED
in RST_STREAM over verified TLS. A blocked CONTINUATION write also checks
that the returned error carries both GOAWAY and the local socket cause.

To test an IIS deployment, serve the repository's tests/origins/range.txt
over HTTPS with a certificate trusted by the test machine. Set
RAWHTTP_TEST_IIS_URL to the full file URL and run the TestIISStaticOriginRanges
integration test. It checks HTTP/1.1 and HTTP/2 separately.

The CLI loopback test retires stream 1 after legacy Upgrade. With
--http2 --retry-h2c-upgrade, the next connection must start with the
HTTP/2 preface. With --http2 alone, it must use the existing HTTP/1.1
fallback and preserve the application request path. Compare the output
file and exit code for each protocol.

For DoStream protocol fallback, accept a 128 KiB non-replayable POST
on a verified TLS server selecting h2, http/1.1 or no ALPN. Compare the
URL, payload and negotiated protocol on both sides. Count one handshake
and one request for each successful case. With strict HTTP/2 and no
ALPN, check the negotiation error and zero application requests.

Hold an HTTP/1.1 or HTTP/2 response open after exactly the configured byte
limit arrives. Read the prefix, close the body while a read waits for EOF,
and check that the read and subsequent reads report net.ErrClosed.

Raw capture compares the exact response prefix over TCP and verified TLS.
Check peer EOF, local Close, cancellation and a custom deadline. A pipe
fixture also makes the connection return EOF after local teardown to
check that cancellation preserves net.ErrClosed and the caller's cause.

In DoStream, deliver 103 responses at and above the configured count on
HTTP/1.1 and HTTP/2. Check that only allowed blocks reach the trace hook,
the final body is unchanged at the exact limit, and callback errors remain
discoverable. Also test the default with a hook and an explicit limit
without a hook. The HTTP/2 WebSocket handshake exercises the same traced
response count and error handling, including an untraced refusal.

When a proxy refuses CONNECT with a 502, vary the reason phrase to include
HTTP/2 diagnostic words. With protocol fallback enabled, the original
failure must remain visible and the proxy must see one CONNECT. In the
same suite, check recognized ALPN and HTTP_1_1_REQUIRED fallback, the
h2c retry and strict protocol controls.

Select an application protocol other than HTTP during a verified TLS
handshake. Do and DoStream with fallback enabled must retain the
negotiation error and selected ALPN, with one handshake and zero HTTP
requests. Also run the recognized HTTP/1.1 and absent-ALPN cases.

For CLI ALPN diagnostics, verify the server certificate and ask for strict
HTTP/2. In JSON and XML, check the alpn operation and exact selected value
when the peer chooses HTTP/1.1 or omits ALPN. Check that the origin receives
no HTTP requests. Round-trip an opaque ALPN value through both formats to
verify that its bytes survive base64 encoding.

Fill a stream's HTTP/2 frame queue, then process GOAWAY excluding that
stream while a lower-numbered stream remains active. The active stream
must receive its complete body without draining the rejected queue first.
The rejected stream must expose its queued partial body and the first
GOAWAY that excluded it, including after a second GOAWAY.

Advertise a 32 KiB HTTP/2 stream window and block the first response's
application writer. The origin must remain unable to complete its 256 KiB
body while the second response receives 96 KiB on the same connection.
Release the writer and compare the full first body and accepted count.
Verify that fragmented small receives batch stream and connection credit.

With a blocked writer on one HTTP/2 stream, send a burst of 512 flushed
one-byte DATA chunks, then start a second exchange on the same connection.
Compare both bodies and writer count after releasing the blocked writer.
For a saturated queue, verify that the rejected stream drains its prefix,
returns ErrResponseQueueLimit, and sends exactly one CANCEL for its stream
ID before the response reader drains the queue. Repeated DATA after the
limit must leave the second stream free to complete.

Check receive-window accounting at the exact stream and connection
boundaries. Verify that padding spends credit, empty DATA uses zero
credit, and DATA on a closed stream still spends connection credit.
Validate normal credit replenishment and rerun the origin matrix.

Use a peer that stops reading HTTP/2 after sending PING, SETTINGS or DATA
requiring a connection WINDOW_UPDATE. Separately hold the writer slot
while the peer sends WINDOW_UPDATE. The affected connection must report
a typed timeout to both pending streams and preserve already queued data.

Verify that the control timeout configured for a connection reaches both
a blocked write and a contended writer slot. Alternate explicit budgets
on one Sender and compare the connection ID and peer address. A zero
budget and its equivalent one-second setting reuse the same connection.

Set the WebSocket message read limit during opening. A five-byte binary
message split across two frames must succeed at a five-byte limit and
return ErrReadLimit at a four-byte limit. Run both dial methods, with
cleartext and TLS extended CONNECT. For a compressed HTTP/2 echo, apply
the limit at dial time and compare the entire decoded message.

After an HTTP/2 WebSocket message exceeds its read limit, verify masked
Close 1009 on the peer. Also stall the close frame and separately stall
upload completion. The read must finish with the limit error, preserve
the two bytes accepted before the offending fragment, and close the
session within the read context deadline.

The Apache container also serves the fixture through HTTPS. The verifier
generates a temporary certificate and supplies it as a trust root. Run
HTTP/1.1 and HTTP/2 over TLS with HEAD, byte ranges and multipart ranges.
For stored responses, require the expected ALPN and verified chain,
and reuse the same connection for a 200 followed by 304. Compare both
ordered Set-Cookie fields in both responses.

Use a 2049-byte stored-response limit and a 64-byte spill threshold.
Compare response storage and the optional writer byte for byte on HTTP/1
and HTTP/2 for an exact-sized body, an overflow and an overflow with
trailers. For pipelining, send two requests before returning the oversized
first response and check its exact stored prefix and the second call's
unknown outcome.

Set a 1025-byte CLI response limit with a 512-byte spill threshold. On
verified HTTP/1.1 and HTTP/2 TLS connections, decode the JSON and XML
report body and compare the entire prefix. Verify that the report
identifies the body limit and marks the response incomplete.

Use DoFrames with a five-byte body limit and both in-memory storage
and ResponseBodyWriter. A frame crossing the limit contributes only its
allowed prefix to the body. The retained frame list ends at the preceding
complete DATA frame. The next stream on the same connection can return
an exact-fit body successfully.

Enable connection reuse while a proxy returns a CONNECT error whose reason
phrase resembles a socket reset or GOAWAY. Verify that only one CONNECT
arrives. Real socket reset errors and clean typed GOAWAY still take their
existing retry path.

For both HTTP versions, refuse a proxied CONNECT with 502 or end the
connection before response headers. Verify proxy category, operation,
proxy address, typed status or EOF and exactly one CONNECT. Check the
CLI's JSON and XML status field and connection-failure exit code for 407.

Route an origin name available only to a local proxy. Verify the observed
CONNECT authority, the origin TLS name and verified chain for Do and
DoStream over HTTP/1.1 and HTTP/2. Then set ConnectIP and check that only
the tunnel address changes. Test ASCII, IDNA and IPv6 CONNECT authorities.

Capture CONNECT at a local proxy for HTTP/1.1 and HTTP/2 origins. Verify the
authority, matching Host, custom header, Basic proxy credentials and existing
Connection defaults. Confirm that conflicting credentials return validation
errors and that only the valid request opens a connection. Unit checks cover
invalid header fields, repeated singleton fields and body framing.

Return successful CONNECT replies with incidental Content-Length or
Transfer-Encoding fields and verify exact tunneled bytes. Exercise TLS to
both the proxy and the HTTP/1.1 or HTTP/2 origin. Check the typed refusal for
a non-2xx response without a readable body. Compare the full binary payload
when the terminator arrives within the first read or at the cumulative 64 KiB
header limit. Check EOF and connection cleanup for a missing terminator and
rejection after the limit is exhausted.

Hold a local proxy open after receiving CONNECT or after reading the first
TLS handshake record. For HTTP/1.1 and HTTP/2, cancel with a custom cause or
let Proxy.ConnTimeout expire. Check local socket closure, the proxy error
category and address, and the cancellation cause or deadline sentinel.

Capture the SOCKS4 request for HTTP/1.1 and HTTP/2 origins. Verify the IPv4
lookup, destination port, user ID, and explicit IP override, then complete
the origin exchange on the same tunnel. An injected local DNS resolver
checks that the SOCKS4 path queries only for IPv4. Reject an IPv6 override
and a user ID containing a terminator before opening a proxy connection.

For SOCKS5, inspect the proxy's negotiated authentication and exact 255-byte
credentials. Check the ASCII form of an internationalized name on the wire
and in an injected local DNS resolver. Repeat through HTTP/1.1 and HTTP/2
and verify that overlength credentials, password-only configuration, and
scoped IPv6 addresses cause validation errors without opening a connection.

Pass malformed proxy endpoints to HTTP/1.1, HTTP/2 and both WebSocket
openers. Verify the validation category. Run both HTTP versions through
a TCP proxy on IPv6 loopback using both forms of the proxy host literal.
Check default ports, IDNA and scoped IPv6 normalization, including the
proxy TLS identity and an explicit TLS name override.

Through one local CONNECT tunnel to a verified TLS origin, alternate
DoFrames and DoWithOptions. Verify a shared connection ID, proxy peer, ALPN,
TLS verification and timing fields on all returned responses. Include a
DoFrames upload and check metadata on a partial response cut at the body limit.

While an HTTP/2 response writer accepts the first byte and fails, let the
upload time out waiting for flow-control credit on the same stream. Verify
both error causes, retained response status, accepted byte count, and
incomplete response flag. Keep the complete early-response checks green.

Deliver a peer RST_STREAM during an HTTP/2 upload, with send credit available
or while waiting for credit or the shared writer. Verify the peer's reset
code, partial response bytes, reset frame history, and that a second stream
still sends data on the connection. A complete 413 followed by NO_ERROR
keeps the full response and sends no further frames for the closed stream.

Exhaust one stream's pending response queue or trigger a stream-local
flow-control failure. Check that any further upload stops with the same
typed cause while the queued prefix is still available to the response
reader. Verify one local reset and continued activity on a separate stream.

Hold the shared HTTP/2 write slot while a request tries to send a local
reset. Deliver a peer RST_STREAM or a GOAWAY excluding the request's stream
while an earlier stream remains active. Verify that the reset returns with
the write slot still occupied, writes no frame, and leaves the socket open.

Hold the shared writer while a response stream is trying to return credit.
Deliver either END_STREAM or RST_STREAM and verify that the pending update
returns before the control timeout, writes no frame, leaves the receive
window unchanged, and preserves the connection.

Test equivalent repeated and combined Content-Length values in buffered
HTTP/1.1, pipelining, and HTTP/2. Compare original HTTP/1.1 bytes and
verify that a short pipelined body preserves its prefix and unexpected EOF
after the preceding result completes. Conflicting values or empty list
elements must still fail before body delivery.

For buffered HTTP/1.1 and pipelining, exercise chunk sizes, payload delimiters
and trailer termination. Keep the peer open after an invalid delimiter
and verify that it returns a protocol error without waiting for EOF. Check
the exact wire bytes, complete trailers and payload prefix. Close after the
first byte of a valid delimiter to check unexpected EOF.

Check valid token, flag and quoted chunk extensions, including escaped quotes
and semicolons inside quoted values. An open quote, empty extension, or
invalid size returns a protocol error while preserving the previous payload
and the malformed size line in Raw.

For WebSocket receives over HTTP/1.1 and HTTP/2, have the writer cancel as it
accepts the final bytes of a binary message. Delay the cancellation callback
until the read would otherwise return. Check the exact accepted bytes,
the caller's cancellation cause and a cleanup error from closing the session.

For HTTP/2 WebSocket shutdown, send a valid close frame followed by an
orderly stream end, transport error, or unexpected bytes. Verify the same
peer code and UTF-8 reason in every case. Inject a failed or blocked close
reply and check that the caller can inspect both the peer code and the
reply error or closing deadline.

Insert a ping after the first fragment of an HTTP/2 WebSocket message.
Block the automatic pong and verify the accepted binary prefix, deadline,
pipe write error and session cleanup error in the receive result.

Close a live WebSocket refusal body during a pending read. Verify the
accepted prefix and the I/O error matching net.ErrClosed whether the
transport returns EOF or a closed pipe. Repeat the post-close check through
the public HTTP/1.1 and HTTP/2 paths. Check the timeout category and
ErrIncomplete on a stalled HTTP/2 refusal.

Close a DoStream response concurrently while its transport cleanup waits for
the body context. Verify cancellation before cleanup, a single close call and
the same structured error for every caller. At the body limit, close during
the boundary probe and after an overflow. Reads report local closure and
deliver no bytes beyond the limit.

Through the public DoStream path, fail connection setup or the upload
source's Read and inject a separate source Close error. Verify both causes
and the original category, with exactly one Close call, in HTTP/1.1 and HTTP/2.

Send a streaming upload whose Read produces a complete payload and whose
Close returns an error. Check the exact binary payload at the server, both
200 with content and 204 without content, and the original cleanup error
from repeated response Body.Close calls over HTTP/1.1 and HTTP/2. For an
HTTP/1.1 upgrade, verify bidirectional traffic and the same cleanup result.
