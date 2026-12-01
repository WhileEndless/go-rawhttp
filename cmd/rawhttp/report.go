package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	rawhttp "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/cmd/rawhttp/render"
	"golang.org/x/net/http2"
)

// txReport is the structured record of a single request/response transaction,
// emitted by --json / --xml. It is designed to round-trip cleanly through both
// encoding/json and encoding/xml (no maps; headers are ordered key/value lists).
type txReport struct {
	XMLName   xml.Name    `json:"-" xml:"transaction"`
	Tool      string      `json:"tool" xml:"tool"`
	Version   string      `json:"version" xml:"version"`
	Timestamp string      `json:"timestamp" xml:"timestamp"`
	URL       string      `json:"url" xml:"url"`
	ExitCode  int         `json:"exitCode" xml:"exitCode"`
	Success   bool        `json:"success" xml:"success"`
	Redirects int         `json:"redirects" xml:"redirects"`
	Error     string      `json:"error,omitempty" xml:"error,omitempty"`
	Failure   *txFailure  `json:"failure,omitempty" xml:"failure,omitempty"`
	Request   *txRequest  `json:"request,omitempty" xml:"request,omitempty"`
	Response  *txResponse `json:"response,omitempty" xml:"response,omitempty"`
	TLS       *txTLS      `json:"tls,omitempty" xml:"tls,omitempty"`
	Proxy     *txProxy    `json:"proxy,omitempty" xml:"proxy,omitempty"`
	Conn      *txConn     `json:"connection,omitempty" xml:"connection,omitempty"`
	Timing    *txTiming   `json:"timing,omitempty" xml:"timing,omitempty"`
}

// txFailure preserves details shared by transaction and per-request pipeline reports.
type txFailure struct {
	ProxyConnectStatus       int     `json:"proxyConnectStatus,omitempty" xml:"proxyConnectStatus,attr,omitempty"`
	ResponseBodyLimit        bool    `json:"responseBodyLimit,omitempty" xml:"responseBodyLimit,attr,omitempty"`
	ResponseContentLength    bool    `json:"responseContentLengthError,omitempty" xml:"responseContentLengthError,attr,omitempty"`
	Operation                string  `json:"operation,omitempty" xml:"operation,attr,omitempty"`
	TLSSelectedALPN          *string `json:"tlsSelectedAlpn,omitempty" xml:"tlsSelectedAlpn,attr,omitempty"`
	TLSSelectedALPNBase64    string  `json:"tlsSelectedAlpnBase64,omitempty" xml:"tlsSelectedAlpnBase64,attr,omitempty"`
	HTTP2ConnectionErrorCode *uint32 `json:"http2ConnectionErrorCode,omitempty" xml:"http2ConnectionErrorCode,attr,omitempty"`
	TLSVerification          string  `json:"tlsVerification,omitempty" xml:"tlsVerification,attr,omitempty"`
	HTTP2GoAwayErrorCode     *uint32 `json:"http2GoAwayErrorCode,omitempty" xml:"http2GoAwayErrorCode,attr,omitempty"`
	HTTP2DebugDataBase64     string  `json:"http2DebugDataBase64,omitempty" xml:"http2DebugDataBase64,attr,omitempty"`
	OutcomeUnknown           bool    `json:"outcomeUnknown,omitempty" xml:"outcomeUnknown,attr,omitempty"`
	HTTP2LastStreamID        *uint32 `json:"http2LastStreamId,omitempty" xml:"http2LastStreamId,attr,omitempty"`
	HTTP2StreamID            uint32  `json:"http2StreamId,omitempty" xml:"http2StreamId,attr,omitempty"`
	HTTP2ErrorCode           *uint32 `json:"http2ErrorCode,omitempty" xml:"http2ErrorCode,attr,omitempty"`
	Category                 string  `json:"category,omitempty" xml:"category,attr,omitempty"`
	ExitCode                 int     `json:"exitCode" xml:"exitCode,attr"`
	Detail                   string  `json:"detail" xml:"detail"`
	DetailBase64             string  `json:"detailBase64,omitempty" xml:"detailBase64,omitempty"`
	Incomplete               bool    `json:"incomplete" xml:"incomplete,attr"`
	Timeout                  bool    `json:"timeout" xml:"timeout,attr"`
	Canceled                 bool    `json:"canceled" xml:"canceled,attr"`
}

func describeFailure(err error) *txFailure {
	failure := &txFailure{OutcomeUnknown: errors.Is(err, rawhttp.ErrOutcomeUnknown), Category: rawhttp.GetErrorType(err), ExitCode: classifyError(err), Detail: err.Error(), Incomplete: errors.Is(err, rawhttp.ErrIncomplete), Timeout: rawhttp.IsTimeoutError(err), Canceled: errors.Is(err, context.Canceled)}
	failure.DetailBase64 = originalTextBase64(failure.Detail)
	failure.ResponseBodyLimit = errors.Is(err, rawhttp.ErrResponseBodyLimit)
	failure.ResponseContentLength = errors.Is(err, rawhttp.ErrResponseContentLength)
	var transportErr *rawhttp.TransportError
	if errors.As(err, &transportErr) {
		failure.Operation = transportErr.Op
	}
	var proxyErr *rawhttp.ProxyError
	if errors.As(err, &proxyErr) && failure.Category == "proxy" {
		failure.Operation = proxyErr.Operation
	}
	var connectStatus *rawhttp.ProxyConnectStatusError
	if errors.As(err, &connectStatus) {
		failure.ProxyConnectStatus = connectStatus.StatusCode
	}
	var negotiation *rawhttp.HTTP2NegotiationError
	if errors.As(err, &negotiation) {
		failure.TLSSelectedALPNBase64 = originalTextBase64(negotiation.Selected)
		if failure.TLSSelectedALPNBase64 == "" {
			failure.TLSSelectedALPN = &negotiation.Selected
		}
	}
	var verification *tls.CertificateVerificationError
	if errors.As(err, &verification) {
		var authority x509.UnknownAuthorityError
		var hostname x509.HostnameError
		var invalid x509.CertificateInvalidError
		switch {
		case errors.As(verification.Err, &authority):
			failure.TLSVerification = "unknown_authority"
		case errors.As(verification.Err, &hostname):
			failure.TLSVerification = "hostname_mismatch"
		case errors.As(verification.Err, &invalid) && invalid.Reason == x509.Expired:
			failure.TLSVerification = "outside_validity_period"
		default:
			failure.TLSVerification = "verification_failed"
		}
	}
	var connErr http2.ConnectionError
	if errors.As(err, &connErr) {
		code := uint32(connErr)
		failure.HTTP2ConnectionErrorCode = &code
	}
	var reset http2.StreamError
	if errors.As(err, &reset) {
		failure.HTTP2StreamID = reset.StreamID
		code := uint32(reset.Code)
		failure.HTTP2ErrorCode = &code
	}
	var goAway http2.GoAwayError
	if errors.As(err, &goAway) {
		failure.HTTP2LastStreamID = &goAway.LastStreamID
		failure.HTTP2DebugDataBase64 = base64.StdEncoding.EncodeToString([]byte(goAway.DebugData))
		code := uint32(goAway.ErrCode)
		failure.HTTP2GoAwayErrorCode = &code
		if failure.HTTP2ErrorCode == nil {
			failure.HTTP2ErrorCode = &code
		}
	}
	return failure
}

func originalTextBase64(value string) string {
	if isReportText([]byte(value)) {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(value))
}

type txHeader struct {
	Name     string `json:"name" xml:"name,attr"`
	Value    string `json:"value" xml:",chardata"`
	Encoding string `json:"encoding,omitempty" xml:"encoding,attr,omitempty"`
}

func reportHeader(name, value string) txHeader {
	header := txHeader{Name: name, Value: value}
	if !isReportText([]byte(value)) {
		header.Value = base64.StdEncoding.EncodeToString([]byte(value))
		header.Encoding = "base64"
	}
	return header
}

type txBody struct {
	Representation string `json:"representation,omitempty" xml:"representation,attr,omitempty"`
	Size           int64  `json:"size" xml:"size,attr"`
	Encoding       string `json:"encoding" xml:"encoding,attr"` // text | base64 | omitted | none
	Data           string `json:"data,omitempty" xml:",chardata"`
	Note           string `json:"note,omitempty" xml:"note,attr,omitempty"`
}

type txRequest struct {
	Method      string     `json:"method" xml:"method,attr"`
	Target      string     `json:"target" xml:"target,attr"`
	HTTPVersion string     `json:"httpVersion" xml:"httpVersion,attr"`
	Headers     []txHeader `json:"headers" xml:"headers>header"`
	Body        txBody     `json:"body" xml:"body"`
}

type txInformational struct {
	Incomplete       bool       `json:"incomplete,omitempty" xml:"incomplete,attr,omitempty"`
	StatusCode       int        `json:"statusCode" xml:"statusCode,attr"`
	StatusLine       string     `json:"statusLine" xml:"statusLine,attr"`
	StatusLineBase64 string     `json:"statusLineBase64,omitempty" xml:"statusLineBase64,attr,omitempty"`
	Headers          []txHeader `json:"headers" xml:"headers>header"`
}

type txResponse struct {
	ReceivedBodyBytes int64             `json:"receivedBodyBytes" xml:"receivedBodyBytes,attr"`
	StatusCode        int               `json:"statusCode" xml:"statusCode,attr"`
	StatusLine        string            `json:"statusLine" xml:"statusLine,attr"`
	StatusLineBase64  string            `json:"statusLineBase64,omitempty" xml:"statusLineBase64,attr,omitempty"`
	HTTPVersion       string            `json:"httpVersion" xml:"httpVersion,attr"`
	Headers           []txHeader        `json:"headers" xml:"headers>header"`
	Informational     []txInformational `json:"informational,omitempty" xml:"informational>response,omitempty"`
	Trailers          []txHeader        `json:"trailers,omitempty" xml:"trailers>header,omitempty"`
	Body              txBody            `json:"body" xml:"body"`
}

type txTLS struct {
	ALPN          string `json:"alpn" xml:"alpn,attr"`
	ChainVerified bool   `json:"chainVerified" xml:"chainVerified,attr"`
	Version       string `json:"version,omitempty" xml:"version,attr,omitempty"`
	Cipher        string `json:"cipher,omitempty" xml:"cipher,attr,omitempty"`
	ServerName    string `json:"serverName,omitempty" xml:"serverName,attr,omitempty"`
	Resumed       bool   `json:"resumed" xml:"resumed,attr"`
}

type txProxy struct {
	Used bool   `json:"used" xml:"used,attr"`
	Type string `json:"type,omitempty" xml:"type,attr,omitempty"`
	Addr string `json:"addr,omitempty" xml:"addr,attr,omitempty"`
}

type txConn struct {
	ConnectedIP        string `json:"connectedIP,omitempty" xml:"connectedIP,attr,omitempty"`
	ConnectedPort      int    `json:"connectedPort,omitempty" xml:"connectedPort,attr,omitempty"`
	LocalAddr          string `json:"localAddr,omitempty" xml:"localAddr,attr,omitempty"`
	RemoteAddr         string `json:"remoteAddr,omitempty" xml:"remoteAddr,attr,omitempty"`
	NegotiatedProtocol string `json:"negotiatedProtocol,omitempty" xml:"negotiatedProtocol,attr,omitempty"`
	Reused             bool   `json:"reused" xml:"reused,attr"`
}

type txTiming struct {
	DNSMs   float64 `json:"dnsMs" xml:"dnsMs,attr"`
	TCPMs   float64 `json:"tcpMs" xml:"tcpMs,attr"`
	TLSMs   float64 `json:"tlsMs" xml:"tlsMs,attr"`
	TTFBMs  float64 `json:"ttfbMs" xml:"ttfbMs,attr"`
	TotalMs float64 `json:"totalMs" xml:"totalMs,attr"`
}

// emitReport builds and writes the structured transaction report. res may be a
// partial result (request only) when the request failed. Returns the process
// exit code.
func emitReport(cfg *Config, res *result, reqErr error) int {
	report := buildReport(cfg, res, reqErr)

	var (
		out []byte
		err error
	)
	if cfg.XMLOut {
		out, err = xml.MarshalIndent(report, "", "  ")
		out = append([]byte(xml.Header), append(out, '\n')...)
	} else {
		out, err = json.MarshalIndent(report, "", "  ")
		out = append(out, '\n')
	}
	if err != nil {
		return reportOutputFailure(res, report.ExitCode, reqErr, fmt.Errorf("could not encode report: %w", err))
	}

	w, _, closeFn, oerr := outputWriter(cfg)
	if oerr != nil {
		return reportOutputFailure(res, report.ExitCode, reqErr, oerr)
	}
	n, writeErr := w.Write(out)
	if n != len(out) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if werr := errors.Join(writeErr, closeFn()); werr != nil {
		return reportOutputFailure(res, report.ExitCode, reqErr, werr)
	}

	return report.ExitCode
}

// If the destination fails, stderr is the only remaining transaction record.
func reportOutputFailure(res *result, code int, reqErr, outputErr error) int {
	fmt.Fprintf(os.Stderr, "rawhttp: report output: %v\n", outputErr)
	if reqErr != nil {
		fmt.Fprintf(os.Stderr, "rawhttp: transaction (exit %d): %v\n", code, reqErr)
	} else if code == exitHTTPError {
		fmt.Fprintf(os.Stderr, "rawhttp: transaction (exit %d): HTTP status %d\n", code, res.resp.StatusCode)
	}
	return exitGenericError
}

func transactionExitCode(cfg *Config, res *result, reqErr error) int {
	if reqErr != nil {
		return classifyError(reqErr)
	}
	if cfg.Fail && res != nil && res.resp != nil && res.resp.StatusCode >= 400 {
		return exitHTTPError
	}
	return exitOK
}

// HTTP/2 framing errors can identify the protocol before any response headers.
func reportProtocol(res *result, err error) string {
	if res != nil && res.resp != nil && res.resp.HTTPVersion != "" {
		return res.resp.HTTPVersion
	}
	var reset http2.StreamError
	var goAway http2.GoAwayError
	var connErr http2.ConnectionError
	if errors.As(err, &reset) || errors.As(err, &goAway) || errors.As(err, &connErr) {
		return "HTTP/2"
	}
	return ""
}

func buildReport(cfg *Config, res *result, reqErr error) *txReport {
	max := cfg.MaxRenderSize
	if max <= 0 {
		max = defaultMaxRenderSize
	}

	code := transactionExitCode(cfg, res, reqErr)
	rep := &txReport{
		Tool:      "rawhttp",
		Version:   appVersion(),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		URL:       cfg.URL,
		Success:   code == exitOK,
		ExitCode:  code,
	}
	negProto := reportProtocol(res, reqErr)
	if res != nil {
		rep.Redirects = res.numRedirects
		if res.finalURL != nil {
			rep.URL = res.finalURL.String()
		}
		if len(res.reqHead) > 0 {
			// Represent the request on the protocol it actually travelled on (for
			// HTTP/2 this is the h2 form: HTTP/2 line, lowercase headers, :authority).
			rep.Request = buildReqReport(requestView(res.reqHead, negProto), res.reqBody, max)
		}
	}
	if reqErr != nil {
		rep.Error = describeError(reqErr)
		rep.Failure = describeFailure(reqErr)
	}

	if res != nil && res.resp != nil {
		resp := res.resp
		rep.Response = buildRespReport(resp, max, cfg.compressEnabled())
		rep.Conn = &txConn{
			ConnectedIP:        resp.ConnectedIP,
			ConnectedPort:      resp.ConnectedPort,
			LocalAddr:          resp.LocalAddr,
			RemoteAddr:         resp.RemoteAddr,
			NegotiatedProtocol: resp.NegotiatedProtocol,
			Reused:             resp.ConnectionReused,
		}
		if resp.TLSVersion != "" || resp.TLSCipherSuite != "" {
			rep.TLS = &txTLS{
				Version:       resp.TLSVersion,
				Cipher:        resp.TLSCipherSuite,
				ServerName:    resp.TLSServerName,
				ALPN:          resp.TLSALPN,
				ChainVerified: resp.TLSChainVerified,
				Resumed:       resp.TLSResumed,
			}
		}
		if resp.ProxyUsed {
			rep.Proxy = &txProxy{Used: true, Type: resp.ProxyType, Addr: resp.ProxyAddr}
		}
		m := resp.Timings
		rep.Timing = &txTiming{
			DNSMs:   ms(m.DNSLookup),
			TCPMs:   ms(m.TCPConnect),
			TLSMs:   ms(m.TLSHandshake),
			TTFBMs:  ms(m.TTFB),
			TotalMs: ms(m.TotalTime),
		}
	}
	return rep
}

func buildReqReport(headLines []string, body []byte, max int64) *txRequest {
	r := &txRequest{HTTPVersion: "HTTP/1.1"}
	if len(headLines) > 0 {
		fields := strings.SplitN(headLines[0], " ", 3)
		if len(fields) >= 1 {
			r.Method = fields[0]
		}
		if len(fields) >= 2 {
			r.Target = fields[1]
		}
		if len(fields) >= 3 {
			r.HTTPVersion = fields[2]
		}
		r.Headers = parseHeaderLines(headLines[1:])
	}
	r.Body = captureBody(body, max)
	return r
}

func buildRespReport(resp *rawhttp.Response, max int64, decompress bool) *txResponse {
	r := &txResponse{
		ReceivedBodyBytes: resp.BodyBytes,
		StatusCode:        resp.StatusCode,
		StatusLine:        resp.StatusLine,
		StatusLineBase64:  originalTextBase64(resp.StatusLine),
		HTTPVersion:       resp.HTTPVersion,
		Headers:           flattenHeaders(resp.Headers),
	}
	r.Informational = reportInformational(resp)
	r.Trailers = flattenHeaders(resp.Trailers)
	r.Body = captureResponseBody(resp, max, decompress)
	return r
}

func reportInformational(resp *rawhttp.Response) []txInformational {
	var out []txInformational
	for _, interim := range resp.Informational {
		out = append(out, txInformational{
			Incomplete:       interim.Incomplete,
			StatusCode:       interim.StatusCode,
			StatusLine:       interim.StatusLine,
			StatusLineBase64: originalTextBase64(interim.StatusLine),
			Headers:          flattenHeaders(interim.Headers),
		})
	}
	return out
}

// captureBody encodes a request body for the report, capping by size and
// base64-encoding non-text data so the document stays valid.
func captureBody(data []byte, max int64) txBody {
	if len(data) == 0 {
		return txBody{Size: 0, Encoding: "none"}
	}
	if int64(len(data)) > max {
		return txBody{Size: int64(len(data)), Encoding: "omitted", Note: "larger than max-render-size"}
	}
	if isReportText(data) {
		return txBody{Size: int64(len(data)), Encoding: "text", Data: string(data)}
	}
	return txBody{Size: int64(len(data)), Encoding: "base64", Data: base64.StdEncoding.EncodeToString(data)}
}

func captureResponseBody(resp *rawhttp.Response, max int64, decompress bool) txBody {
	// A truncated compressed stream may lack a footer or even a full header.
	// Preserve exactly what the receiver stored for inspection.
	decode := decompress && !resp.Incomplete
	data, note := reportBodyBytes(resp, max, decode)
	if note == reportBodyReadFailure {
		if decode && contentEncoding(resp.Headers) != "" {
			// A decoder can emit bytes before detecting corruption. Fall back
			// to the captured representation for an exact report.
			data, note = reportBodyBytes(resp, max, false)
			if note == "" {
				body := captureBody(data, max)
				body.Representation = "received"
				body.Note = "content decoding failed"
				return body
			}
		}
		if note == reportBodyReadFailure && len(data) > 0 {
			body := captureBody(data, max)
			body.Representation = "received"
			body.Note = "stored body read failed (available prefix only)"
			return body
		}
	}
	if note != "" {
		return txBody{Size: resp.BodyBytes, Encoding: "omitted", Note: note}
	}
	body := captureBody(data, max)
	if !decode && len(data) > 0 && contentEncoding(resp.Headers) != "" {
		body.Representation = "received"
	}
	return body
}

const reportBodyReadFailure = "could not decode or read body"

func reportBodyBytes(resp *rawhttp.Response, max int64, decode bool) ([]byte, string) {
	if resp.Body == nil || resp.BodyBytes == 0 {
		return nil, ""
	}
	if resp.BodyBytes > max {
		return nil, "larger than max-render-size"
	}
	r, err := resp.Body.Reader()
	if err != nil {
		return nil, "could not read body"
	}
	defer r.Close()
	var source io.Reader = r
	if decode {
		source = render.DecompressStream(r, contentEncoding(resp.Headers))
	}
	data, err := readPreview(source, max)
	if int64(len(data)) > max {
		return nil, "decoded body larger than max-render-size"
	}
	if err != nil {
		return data, reportBodyReadFailure
	}
	return data, ""
}

func parseHeaderLines(lines []string) []txHeader {
	out := make([]txHeader, 0, len(lines))
	for _, ln := range lines {
		if name, value, ok := cutHeaderLine(ln); ok {
			out = append(out, reportHeader(name, value))
		}
	}
	return out
}

func flattenHeaders(h map[string][]string) []txHeader {
	keys := make([]string, 0, len(h))
	fieldCount := 0
	for k, values := range h {
		keys = append(keys, k)
		fieldCount += len(values)
	}
	slices.Sort(keys)
	out := make([]txHeader, 0, fieldCount)
	for _, k := range keys {
		for _, v := range h[k] {
			out = append(out, reportHeader(k, v))
		}
	}
	return out
}

func ms(d interface{ Seconds() float64 }) float64 {
	return d.Seconds() * 1000
}

// Both report formats use the same encoding. XML 1.0 cannot represent
// every UTF-8 string, even with character references.
func isReportText(data []byte) bool {
	for len(data) > 0 {
		r, n := utf8.DecodeRune(data)
		if r == utf8.RuneError && n == 1 || r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0xfffe || r == 0xffff {
			return false
		}
		data = data[n:]
	}
	return true
}
