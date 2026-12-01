package main

import (
	"errors"
	"fmt"
	"html/template"
	"os"
	"strings"
	"time"

	rawhttp "github.com/WhileEndless/go-rawhttp"
	"github.com/WhileEndless/go-rawhttp/cmd/rawhttp/render"
)

// htmlData is the template model for the --html report.
type htmlData struct {
	Tool, Version, Timestamp, URL string
	Light                         bool
	Success                       bool
	Error                         string
	Redirects                     int
	Req                           htmlMsg
	Resp                          *htmlMsg
	Stats                         []kv
}

type htmlMsg struct {
	StartLine     string
	Note          string // optional clarification under the start line
	StatusClass   string // "ok"/"redir"/"err" for the response status line
	Headers       []txHeader
	Informational []txInformational
	Trailers      []txHeader
	Body          template.HTML
	HasBody       bool
	Raw           string // raw copy text (HTTP/1.1 form for the request)
	RawH2         string // request only: the HTTP/2 form, when h2 was negotiated
}

type kv struct{ K, V string }

// emitHTMLReport builds a styled, syntax-highlighted HTML report and writes it to
// cfg.HTMLOut. Nothing is printed to stdout.
func emitHTMLReport(cfg *Config, res *result, reqErr error) int {
	max := cfg.MaxRenderSize
	if max <= 0 {
		max = defaultMaxRenderSize
	}
	light := strings.EqualFold(strings.TrimSpace(cfg.Theme), "light")
	style := cfg.Style
	if style == "" {
		style = render.StyleForTheme(cfg.Theme)
	}

	code := transactionExitCode(cfg, res, reqErr)
	data := &htmlData{
		Tool:      "rawhttp",
		Version:   appVersion(),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		URL:       cfg.URL,
		Light:     light,
		Success:   code == exitOK,
	}
	negProto := reportProtocol(res, reqErr)
	if res != nil {
		data.Redirects = res.numRedirects
		if res.finalURL != nil {
			data.URL = res.finalURL.String()
		}
		// Represent the request on the protocol it actually travelled on; for HTTP/2
		// the display and the Copy button both show the real h2 form.
		data.Req = buildHTMLRequest(res, max, style, negProto)
		if strings.Contains(negProto, "2") {
			data.Req.Note = "Shown in HTTP/2 form with lowercase headers and :authority."
		}
	}
	if reqErr != nil {
		data.Error = reqErr.Error()
	} else if code == exitHTTPError {
		data.Error = fmt.Sprintf("HTTP status %d (--fail)", res.resp.StatusCode)
	}
	if res != nil && res.resp != nil {
		m := buildHTMLResponse(res.resp, max, style, cfg.compressEnabled())
		data.Resp = &m
		data.Stats = htmlStats(res.resp)
	}

	f, err := os.Create(cfg.HTMLOut)
	if err != nil {
		return reportOutputFailure(res, code, reqErr, err)
	}
	writeErr := htmlTemplate.Execute(f, data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return reportOutputFailure(res, code, reqErr, fmt.Errorf("could not write HTML report: %w", err))
	}
	if !cfg.Silent {
		fmt.Fprintf(os.Stderr, "rawhttp: wrote HTML report to %s\n", cfg.HTMLOut)
	}

	return code
}

func buildHTMLRequest(res *result, max int64, style, proto string) htmlMsg {
	view := requestView(res.reqHead, proto)
	m := htmlMsg{}
	if len(view) > 0 {
		m.StartLine = view[0]
		m.Headers = parseHeaderLines(view[1:])
	}
	ct := headerValue(view, "Content-Type")
	m.Body, m.HasBody = bodyToHTML(res.reqBody, ct, style, max)
	if int64(len(res.reqBody)) > max || !isReportText(res.reqBody) || hasEncodedHeader(m.Headers) {
		return m
	}
	m.Raw = strings.Join(res.reqHead, "\r\n") + "\r\n\r\n" + string(res.reqBody)
	if strings.Contains(proto, "2") {
		m.RawH2 = strings.Join(toHTTP2View(res.reqHead), "\r\n") + "\r\n\r\n" + string(res.reqBody)
	}
	return m
}

func buildHTMLResponse(resp *rawhttp.Response, max int64, style string, decode bool) htmlMsg {
	m := htmlMsg{StartLine: resp.StatusLine, StatusClass: statusClass(resp.StatusCode)}
	m.Headers = flattenHeaders(resp.Headers)
	m.Informational = reportInformational(resp)
	m.Trailers = flattenHeaders(resp.Trailers)
	ct := firstHeader(resp.Headers, "Content-Type")
	encoding := strings.TrimSpace(contentEncoding(resp.Headers))
	if resp.BodyBytes > 0 && encoding != "" && !strings.EqualFold(encoding, "identity") && (!decode || resp.Incomplete) {
		m.Body = template.HTML(fmt.Sprintf("[%d encoded bytes]", resp.BodyBytes))
		m.HasBody = true
		return m
	}
	body, note := reportBodyBytes(resp, max, decode)
	if note != "" {
		m.Body = template.HTML(template.HTMLEscapeString("[" + note + "]"))
		m.HasBody = true
		return m
	}
	m.Body, m.HasBody = bodyToHTML(body, ct, style, max)
	// Copy text = head + DECOMPRESSED, UTF-8 body, so the copy button never yields
	// gzipped bytes and the HTML document stays valid UTF-8 (resp.Raw holds the
	// still-compressed body, which we deliberately avoid).
	decoded := render.DecodeCharset(body, ct)
	if !hasEncodedHeader(m.Headers) && isReportText(decoded) {
		m.Raw = strings.Join(extractHeadLines(resp), "\r\n") + "\r\n\r\n" + string(decoded)
	}
	return m
}

func hasEncodedHeader(headers []txHeader) bool {
	for _, h := range headers {
		if h.Encoding != "" {
			return true
		}
	}
	return false
}

// bodyToHTML beautifies and syntax-highlights a body to inline-styled HTML, or
// returns a placeholder for binary/oversized bodies.
func bodyToHTML(body []byte, contentType, style string, max int64) (template.HTML, bool) {
	if len(body) == 0 {
		return "", false
	}
	if int64(len(body)) > max {
		return template.HTML(template.HTMLEscapeString(fmt.Sprintf("[%d bytes — too large to render]", len(body)))), true
	}
	if render.LooksBinary(body, contentType) {
		return template.HTML(template.HTMLEscapeString(fmt.Sprintf("[%d bytes of binary data not shown]", len(body)))), true
	}
	lang := render.DetectLang(contentType, body)
	pretty := render.Beautify(render.DecodeCharset(body, contentType), lang)
	return template.HTML(render.HighlightHTML(string(pretty), lang, style)), true
}

func htmlStats(resp *rawhttp.Response) []kv {
	var s []kv
	add := func(k, v string) {
		if v != "" {
			s = append(s, kv{k, v})
		}
	}
	add("Connected IP", resp.ConnectedIP)
	if resp.ConnectedPort != 0 {
		add("Port", fmt.Sprintf("%d", resp.ConnectedPort))
	}
	add("Protocol", resp.NegotiatedProtocol)
	add("HTTP version", resp.HTTPVersion)
	if resp.ConnectionReused {
		add("Connection", "reused")
	}
	add("TLS", strings.TrimSpace(resp.TLSVersion+" "+resp.TLSCipherSuite))
	add("TLS SNI", resp.TLSServerName)
	if resp.ProxyUsed {
		add("Proxy", resp.ProxyType+" "+resp.ProxyAddr)
	}
	m := resp.Timings
	add("DNS", fmtMs(m.DNSLookup))
	add("TCP connect", fmtMs(m.TCPConnect))
	add("TLS handshake", fmtMs(m.TLSHandshake))
	add("TTFB", fmtMs(m.TTFB))
	add("Total", fmtMs(m.TotalTime))
	return s
}

func fmtMs(d interface{ Seconds() float64 }) string {
	ms := d.Seconds() * 1000
	if ms <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f ms", ms)
}

func statusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "ok"
	case code >= 300 && code < 400:
		return "redir"
	case code >= 400:
		return "err"
	default:
		return ""
	}
}

func headerValue(headLines []string, name string) string {
	for _, h := range headLines {
		if n, v, ok := strings.Cut(h, ":"); ok && strings.EqualFold(strings.TrimSpace(n), name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
