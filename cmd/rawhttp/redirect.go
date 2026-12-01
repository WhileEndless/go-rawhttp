package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	rawhttp "github.com/WhileEndless/go-rawhttp"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

// result bundles the final response with the redirect count for -w.
type result struct {
	resp         *rawhttp.Response
	numRedirects int
	finalURL     *url.URL
	reqHead      []string // final request head lines (request line + headers)
	reqBody      []byte   // final request body
}

// errTooManyRedirects signals that --max-redirs was exceeded (curl exit 47).
var errTooManyRedirects = fmt.Errorf("maximum number of redirects reached")

// DoWithRedirects executes the request and, when -L is set, follows 3xx
// responses. The library never auto-follows, so the loop rebuilds the request
// and options for each hop. cfg is cloned once so cross-host header drops do
// not leak back to the caller.
func DoWithRedirects(ctx context.Context, sender *rawhttp.Sender, cfg *Config, u *url.URL, tr *tracer) (*result, error) {
	cur := cloneConfig(cfg)
	t, curURL, err := parseTarget(u.String())
	if err != nil {
		return nil, err
	}
	req, headLines, err := BuildRequest(cur, t, curURL)
	if err != nil {
		return nil, err
	}

	for redirects := 0; ; redirects++ {
		opts, err := BuildOptions(cur, t)
		if err != nil {
			return nil, err
		}

		reqBody := requestBodyBytes(req)
		resp, err := sender.Do(ctx, req, opts)
		if err != nil {
			// Show the request we attempted (HTTP/1.1 form, no wire info), then
			// return a partial result so callers (e.g. --json) can still report it.
			tr.requestLines(headLines, reqBody)
			return &result{resp: resp, numRedirects: redirects, finalURL: curURL, reqHead: headLines, reqBody: reqBody}, err
		}
		// Print after the exchange so the request can be shown in the protocol form
		// actually negotiated on the wire (known once the response is in):
		// connection/ALPN info, then the request, then the response.
		tr.connInfo(resp)
		tr.requestLines(requestView(headLines, resp.HTTPVersion), reqBody)
		tr.responseHead(resp)

		current := &result{resp: resp, numRedirects: redirects, finalURL: curURL, reqHead: headLines, reqBody: reqBody}
		if !cur.FollowRedirects || !isRedirect(resp.StatusCode) {
			return current, nil
		}
		loc, err := redirectLocation(resp)
		if err != nil || loc == "" {
			return current, err
		}

		if redirects >= cur.MaxRedirs {
			return current, errTooManyRedirects
		}

		nextReq, next, err := redirectRequest(req, curURL, loc, resp.StatusCode)
		if err != nil {
			return current, err
		}
		stripRedirectCredentials(cur, curURL, next)
		t, curURL, err = parseTarget(next.String())
		if err != nil {
			return current, err
		}
		req = nextReq
		head, _, _ := bytes.Cut(req, []byte("\r\n\r\n"))
		headLines = splitCRLFLines(string(head))
		tr.redirect(next.String())
		closeResp(resp)
	}
}

// Build a redirect from the actual transmitted message. A 307/308 replay
// also works when its original body came from stdin or a multipart encoder.
func redirectRequest(wire []byte, origin *url.URL, location string, status int) ([]byte, *url.URL, error) {
	reader := bufio.NewReader(bytes.NewReader(wire))
	r, err := http.ReadRequest(reader)
	if err != nil {
		return nil, nil, fmt.Errorf("reading request for redirect: %w", err)
	}
	defer r.Body.Close()
	base := *origin
	base.Path, base.RawPath, base.RawQuery, base.ForceQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery, r.URL.ForceQuery
	next, err := base.Parse(location)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid redirect target: %w", err)
	}
	if next.Hostname() == "" || (next.Scheme != "http" && next.Scheme != "https") {
		return nil, nil, fmt.Errorf("unsupported redirect target %q", next.String())
	}
	if !sameOrigin(origin, next) {
		r.Host = next.Host
		dropCredentialFields(r.Header)
		dropCredentialFields(r.Trailer)
		if (status == 307 || status == 308) && len(r.TransferEncoding) != 0 {
			r.Body = &redirectBody{ReadCloser: r.Body, req: r}
		}
	}
	r.URL = next
	r.RequestURI = ""
	if status == 301 || status == 302 || status == 303 {
		if r.Method != http.MethodHead {
			r.Method = http.MethodGet
		}
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, nil, err
		}
		r.Body = http.NoBody
		r.ContentLength = 0
		r.TransferEncoding = nil
		r.Trailer = nil
		for _, key := range []string{"Content-Length", "Content-Type", "Content-Encoding", "Expect", "Trailer", "Transfer-Encoding"} {
			r.Header.Del(key)
		}
	}
	var out bytes.Buffer
	if err := r.Write(&out); err != nil {
		return nil, nil, err
	}
	if _, err := reader.Peek(1); err != io.EOF {
		return nil, nil, fmt.Errorf("redirect requires one complete request")
	}
	return out.Bytes(), next, nil
}

func dropCredentialFields(fields http.Header) {
	fields.Del("Authorization")
	fields.Del("Cookie")
	fields.Del("Proxy-Authorization")
}

// ReadRequest fills the trailer map when the chunked body reaches EOF.
// Remove newly populated credentials before Request.Write emits those fields.
type redirectBody struct {
	io.ReadCloser
	req *http.Request
}

func (b *redirectBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		dropCredentialFields(b.req.Trailer)
	}
	return n, err
}

func stripRedirectCredentials(cfg *Config, from, to *url.URL) {
	if !sameOrigin(from, to) {
		// Drop credentials when the origin changes (curl default).
		cfg.User = ""
		cfg.Cookie = ""
		cfg.Headers = dropHeaders(cfg.Headers, "authorization", "cookie", "proxy-authorization", "host")
		// A pinned --connect-ip was meant for the original host only; do not force
		// an unrelated redirect target onto it (correctness + SSRF safety).
		// --resolve/--connect-to are re-evaluated per hop against the new host.
		cfg.ConnectIP = ""
		cfg.SNI = ""
		cfg.CertFile = ""
		cfg.KeyFile = ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		return fmt.Sprint(defaultPort(u.Scheme))
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func isRedirect(code int) bool {
	switch code {
	case 301, 302, 303, 307, 308:
		return true
	}
	return false
}

// Location carries one URI. A comma can be part of its path or query.
func redirectLocation(resp *rawhttp.Response) (string, error) {
	values := resp.HeaderValues("Location")
	switch len(values) {
	case 0:
		return "", nil
	case 1:
		return values[0], nil
	default:
		return "", rawerrors.NewProtocolError("redirect response contains multiple Location fields", nil)
	}
}

// firstHeader returns the first value of a header, case-insensitively.
func firstHeader(h map[string][]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func dropHeaders(headers []string, names ...string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	var out []string
	for _, h := range headers {
		name, _, ok := splitHeader(h)
		if ok && drop[strings.ToLower(name)] {
			continue
		}
		out = append(out, h)
	}
	return out
}

// cloneConfig makes a shallow copy with independent slices so per-hop mutations
// do not affect the original.
func cloneConfig(cfg *Config) *Config {
	c := *cfg
	c.Headers = append([]string(nil), cfg.Headers...)
	c.Data = append([]dataArgument(nil), cfg.Data...)
	c.Forms = append([]string(nil), cfg.Forms...)
	return &c
}

func closeResp(resp *rawhttp.Response) {
	if resp == nil {
		return
	}
	if resp.Body != nil {
		resp.Body.Close()
	}
	if resp.Raw != nil {
		resp.Raw.Close()
	}
}
