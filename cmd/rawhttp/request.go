package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/WhileEndless/go-rawhttp/internal/http2target"
	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
)

// target captures everything about the connection endpoint derived from a URL.
type target struct {
	scheme string
	host   string
	port   int
	path   string // path + query, ready for the request line
}

// parseTarget parses a raw URL string into a target, applying curl-style
// defaults (scheme http, path "/", default ports).
func parseTarget(raw string) (*target, *url.URL, error) {
	if raw == "" {
		return nil, nil, fmt.Errorf("no URL specified")
	}
	// curl lets you omit the scheme; default to http://
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("could not parse URL %q: %w", raw, err)
	}
	if u.Hostname() == "" {
		return nil, nil, fmt.Errorf("could not parse host from URL %q", raw)
	}

	t := &target{scheme: strings.ToLower(u.Scheme), host: u.Hostname()}
	if t.scheme == "" {
		t.scheme = "http"
	}
	t.port = defaultPort(t.scheme)
	if p := u.Port(); p != "" {
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 {
			return nil, nil, fmt.Errorf("target port must be between 1 and 65535")
		}
		t.port = int(port)
	}

	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.ForceQuery || u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	t.path = path
	return t, u, nil
}

func defaultPort(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

// hostHeader returns the value for the Host header, omitting the port when it
// is the default for the scheme (matching curl).
func (t *target) hostHeader() string {
	if t.port == defaultPort(t.scheme) {
		if strings.Contains(t.host, ":") {
			return "[" + t.host + "]"
		}
		return t.host
	}
	return net.JoinHostPort(t.host, strconv.Itoa(t.port))
}

// BuildRequest assembles the raw HTTP/1.1 request bytes for the given config
// and target. It returns the full request bytes plus the "head" lines (request
// line + headers) for verbose output. The --raw-request input path normalizes header line endings.
func BuildRequest(cfg *Config, t *target, u *url.URL) (full []byte, headLines []string, err error) {
	if cfg.RawRequest != "" {
		return buildRawRequest(cfg.RawRequest, cfg.MaxRawRequestBytes, cfg.RejectRawNormalization)
	}

	// 1. Build the body first so we know Content-Length / Content-Type.
	body, autoContentType, err := buildBody(cfg)
	if err != nil {
		return nil, nil, err
	}

	// 2. -G: move data into the query string and drop the body.
	path := t.path
	method := cfg.Method
	if cfg.Get && len(body) > 0 {
		sep := "?"
		if u.ForceQuery && u.RawQuery == "" {
			sep = ""
		} else if strings.Contains(path, "?") {
			sep = "&"
		}
		path += sep + string(body)
		body = nil
		autoContentType = ""
		if method == "" {
			method = "GET"
		}
	}

	// Every explicit body source supplies an implied media type, even at zero bytes.
	hasBody := autoContentType != "" && !cfg.Get

	// 3. Resolve method.
	if method == "" {
		switch {
		case cfg.Head:
			method = "HEAD"
		case hasBody:
			method = "POST"
		default:
			method = "GET"
		}
	}

	// 4. Header assembly. userSet tracks which header names the user provided
	//    so we can suppress the corresponding defaults.
	userSet := map[string]bool{}
	for _, h := range cfg.Headers {
		if name, _, ok := splitHeader(h); ok {
			userSet[strings.ToLower(name)] = true
		}
	}

	var head bytes.Buffer
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\n", method, path)

	emit := func(name, value string) {
		fmt.Fprintf(&head, "%s: %s\r\n", name, value)
	}
	emitDefault := func(name, value string) {
		if !userSet[strings.ToLower(name)] {
			emit(name, value)
		}
	}

	// Host is mandatory and always emitted unless the user overrides it.
	emitDefault("Host", t.hostHeader())

	ua := cfg.UserAgent
	if ua == "" {
		ua = "rawhttp/" + appVersion()
	}
	emitDefault("User-Agent", ua)
	emitDefault("Accept", "*/*")

	if cfg.User != "" {
		token := base64.StdEncoding.EncodeToString([]byte(cfg.User))
		emitDefault("Authorization", "Basic "+token)
	}
	if cfg.Cookie != "" {
		emitDefault("Cookie", cfg.Cookie)
	}
	if cfg.Referer != "" {
		emitDefault("Referer", cfg.Referer)
	}
	if cfg.compressEnabled() {
		emitDefault("Accept-Encoding", "gzip, deflate, br")
	}
	if cfg.Range != "" {
		emitDefault("Range", "bytes="+normalizeRange(cfg.Range))
	}
	if cfg.NoKeepalive {
		emitDefault("Connection", "close")
	}

	// Body framing headers. A user-supplied Content-Length is sent verbatim (like
	// curl) — we never silently override it. Content-Length is auto-computed only
	// when the user did not provide one (and not for chunked bodies), unless
	// --no-content-length suppresses the automatic header entirely.
	if hasBody {
		emitDefault("Content-Type", autoContentType)
		if !userSet["content-length"] && !userSet["transfer-encoding"] && !cfg.NoContentLength {
			emit("Content-Length", fmt.Sprintf("%d", len(body)))
		}
	}

	// Surface a user-supplied Content-Length that disagrees with the real body
	// size: the server will likely reject the request, and the usual cause is the
	// body being truncated at a NUL byte on the command line (the @file hint fixes
	// it). We do NOT override the value — a raw tool must send exactly what was asked.
	if hasBody && userSet["content-length"] && (!cfg.Silent || cfg.Verbose) {
		if cl, ok := headerInt(cfg.Headers, "Content-Length"); ok && cl != int64(len(body)) {
			fmt.Fprintf(os.Stderr,
				"rawhttp: warning: Content-Length (%d) does not match the request body size (%d) — the body is likely truncated (e.g. a NUL byte cut it on the command line). Send the body from a file: --data-binary @file\n",
				cl, len(body))
		}
	}

	// User headers last, in the order given. An empty value ("Name:") removes a header.
	for _, h := range cfg.Headers {
		name, value, ok := splitHeader(h)
		if !ok {
			continue
		}
		if value == "" {
			continue // header removal
		}
		emit(name, value)
	}

	head.WriteString("\r\n")
	headBytes := head.Bytes()

	headLines = splitCRLFLines(string(headBytes))
	// A buffered multipart file often leaves room for the request head.
	// Reuse that allocation instead of duplicating the entire upload.
	if cap(body)-len(body) >= len(headBytes) {
		full = body[:len(body)+len(headBytes)]
		copy(full[len(headBytes):], body)
		copy(full, headBytes)
		return full, headLines, nil
	}
	return append(headBytes, body...), headLines, nil
}

// buildRawRequest reads a complete raw HTTP request from a file (or stdin when
// path is "-"), normalises line endings, and guarantees a header terminator.
func buildRawRequest(path string, limit int64, rejectNormalization bool) ([]byte, []string, error) {
	input, err := readRawInput(path, limit)
	if err != nil {
		return nil, nil, err
	}
	full, err := prepareRawInput(input, rejectNormalization)
	if err != nil {
		return nil, nil, err
	}
	headEnd := bytes.Index(full, []byte("\r\n\r\n"))
	return full, splitCRLFLines(string(full[:headEnd+2])), nil
}

func readRawInput(path string, limit int64) ([]byte, error) {
	var raw []byte
	var err error
	if path != "-" && limit == 0 {
		raw, err = os.ReadFile(path)
	} else {
		input := os.Stdin
		if path != "-" {
			input, err = os.Open(path)
			if err != nil {
				return nil, fmt.Errorf("could not open raw request: %w", err)
			}
			defer input.Close()
		}
		if limit > 0 {
			raw, err = readPreview(input, limit)
			if int64(len(raw)) > limit {
				return nil, rawerrors.NewValidationError(fmt.Sprintf("raw request exceeds %d input bytes", limit))
			}
		} else {
			raw, err = io.ReadAll(input)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("could not read raw request: %w", err)
	}
	return raw, nil
}

func prepareRawInput(raw []byte, rejectNormalization bool) ([]byte, error) {
	// Normalize only the header section. Binary payloads can contain LF bytes.
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	n := 4
	head := raw
	if end >= 0 {
		head = raw[:end]
	}
	if lf := bytes.Index(head, []byte("\n\n")); lf >= 0 {
		end, n = lf, 2
		head = raw[:end]
	}
	text := strings.ReplaceAll(string(head), "\r\n", "\n")
	text = strings.TrimRight(text, "\n")
	normalized := strings.ReplaceAll(text, "\n", "\r\n") + "\r\n\r\n"
	if end >= 0 && normalized == string(raw[:end+n]) {
		return raw, nil
	}
	if rejectNormalization {
		return nil, rawerrors.NewValidationError("raw request requires header normalization")
	}
	if end < 0 {
		return []byte(normalized), nil
	}
	return append([]byte(normalized), raw[end+n:]...), nil
}

// buildBody assembles the request body from -d / --data-binary / --data-raw or
// -F multipart forms, returning the body and the implied Content-Type.
func buildBody(cfg *Config) ([]byte, string, error) {
	if len(cfg.Forms) > 0 {
		return buildMultipart(cfg.Forms)
	}

	parts := make([][]byte, 0, len(cfg.Data))
	for _, arg := range cfg.Data {
		part, err := arg.decode()
		if err != nil {
			return nil, "", err
		}
		parts = append(parts, part)
	}

	if len(parts) == 0 {
		return nil, "", nil
	}
	const contentType = "application/x-www-form-urlencoded"
	if len(parts) == 1 {
		return parts[0], contentType, nil
	}
	return bytes.Join(parts, []byte("&")), contentType, nil
}

func (arg dataArgument) decode() ([]byte, error) {
	switch arg.flag {
	case "data", "data-binary":
		return readDataArg(arg.value, arg.flag == "data")
	case "data-raw":
		return []byte(arg.value), nil
	case "data-hex":
		return readEncodedDataArg(arg.value, decodeHex)
	case "data-base64":
		return readEncodedDataArg(arg.value, decodeBase64)
	case "data-urlencode":
		value, err := urlencodeDataArg(arg.value)
		return []byte(value), err
	default:
		return nil, fmt.Errorf("unknown data option %q", arg.flag)
	}
}

// urlencodeDataArg implements curl's --data-urlencode forms:
//
//	content        -> urlencode(content)
//	=content       -> urlencode(content)
//	name=content   -> name=urlencode(content)
//	@file          -> urlencode(file contents)
//	name@file      -> name=urlencode(file contents)
func urlencodeDataArg(arg string) (string, error) {
	i := strings.IndexAny(arg, "=@")
	if i < 0 {
		return url.QueryEscape(arg), nil
	}
	name, sep, rest := arg[:i], arg[i], arg[i+1:]
	if sep == '@' {
		data, err := os.ReadFile(rest)
		if err != nil {
			return "", fmt.Errorf("could not read data file %q: %w", rest, err)
		}
		rest = string(data)
	}
	if name == "" {
		return url.QueryEscape(rest), nil
	}
	return name + "=" + url.QueryEscape(rest), nil
}

// normalizeRange strips an optional leading "bytes=" so callers can always
// prefix it themselves.
func normalizeRange(r string) string {
	return strings.TrimPrefix(strings.TrimSpace(r), "bytes=")
}

// readDataArg resolves a -d/--data-binary argument. A leading '@' reads a file.
// When strip is true, CR and LF are removed (curl's -d behaviour).
func readDataArg(arg string, strip bool) ([]byte, error) {
	if strings.HasPrefix(arg, "@") {
		path := arg[1:]
		var data []byte
		var err error
		if path == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(path)
		}
		if err != nil {
			return nil, fmt.Errorf("could not read data file %q: %w", path, err)
		}
		if strip {
			kept := data[:0]
			for _, octet := range data {
				if octet != '\r' && octet != '\n' {
					kept = append(kept, octet)
				}
			}
			data = kept
		}
		return data, nil
	}
	return []byte(arg), nil
}

// readEncodedDataArg resolves a --data-hex / --data-base64 argument. A leading
// '@' reads the encoded text from a file ('-' = stdin); otherwise the argument
// itself is the encoded text. The decoded raw bytes are returned directly. Because the value is
// transported as ASCII hex/base64, NUL and other binary bytes survive the shell
// (which would truncate a literal $'...\x00...' argument at the first NUL).
func readEncodedDataArg(arg string, decode func(string) ([]byte, error)) ([]byte, error) {
	enc := arg
	if strings.HasPrefix(arg, "@") {
		path := arg[1:]
		var data []byte
		var err error
		if path == "-" {
			data, err = io.ReadAll(os.Stdin)
		} else {
			data, err = os.ReadFile(path)
		}
		if err != nil {
			return nil, fmt.Errorf("could not read data file %q: %w", path, err)
		}
		enc = string(data)
	}
	return decode(enc)
}

// decodeHex decodes hex text, tolerating surrounding whitespace, newlines and an
// optional "0x" prefix so pasted/file input "just works".
func decodeHex(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid --data-hex value: %w", err)
	}
	return b, nil
}

// decodeBase64 decodes base64 text, tolerating whitespace/newlines and accepting
// both standard and URL alphabets, with or without padding.
func decodeBase64(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, fmt.Errorf("invalid --data-base64 value")
}

// buildMultipart constructs a multipart/form-data body from -F specs. Each spec
// is "name=value", "name=@file" (file upload) or "name=<file" (file as value).
func buildMultipart(forms []string) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)

	for _, f := range forms {
		name, value, found := strings.Cut(f, "=")
		if !found {
			return nil, "", rawerrors.NewValidationError("invalid --form value (expected name=value)")
		}
		if !httpguts.ValidHeaderFieldValue(name) {
			return nil, "", rawerrors.NewValidationError("invalid control character in multipart field name")
		}
		switch {
		case strings.HasPrefix(value, "@"):
			path, ctype, err := formUploadSpec(value[1:])
			if err != nil {
				return nil, "", err
			}
			filename := filepath.Base(path)
			if !httpguts.ValidHeaderFieldValue(filename) {
				return nil, "", rawerrors.NewValidationError("invalid control character in multipart filename")
			}
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition",
				fmt.Sprintf(`form-data; name="%s"; filename="%s"`,
					formQuotes.Replace(name), formQuotes.Replace(filename)))
			if ctype != "" {
				h.Set("Content-Type", ctype)
			}
			fw, err := w.CreatePart(h)
			if err != nil {
				return nil, "", err
			}
			if err := copyFormFile(&buf, fw, path); err != nil {
				return nil, "", err
			}
		case strings.HasPrefix(value, "<"):
			path := value[1:]
			fw, err := w.CreateFormField(name)
			if err != nil {
				return nil, "", err
			}
			if err := copyFormFile(&buf, fw, path); err != nil {
				return nil, "", err
			}
		default:
			if err := w.WriteField(name, value); err != nil {
				return nil, "", err
			}
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

// Copy directly into the multipart body via the part writer. Reserve space
// for regular files and the closing boundary, limiting speculative growth
// in case a file shrinks between Stat and Read.
func copyFormFile(buf *bytes.Buffer, part io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return rawerrors.NewIOError(fmt.Sprintf("reading form file %q", path), err)
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
		const maxReserve = 64 << 20
		buf.Grow(int(min(info.Size(), maxReserve)) + 128)
	}
	if _, err := io.Copy(part, f); err != nil {
		return rawerrors.NewIOError(fmt.Sprintf("reading form file %q", path), err)
	}
	return nil
}

// A semicolon belongs to the path unless it starts the supported type option.
func formUploadSpec(spec string) (path, contentType string, err error) {
	for i := range spec {
		if spec[i] != ';' {
			continue
		}
		value, ok := strings.CutPrefix(strings.TrimLeft(spec[i+1:], " \t"), "type=")
		if !ok {
			continue
		}
		value = strings.Trim(value, " \t")
		mediaType, _, parseErr := mime.ParseMediaType(value)
		if parseErr != nil || !strings.Contains(mediaType, "/") || !httpguts.ValidHeaderFieldValue(value) {
			return "", "", rawerrors.NewValidationError("invalid multipart content type")
		}
		return spec[:i], value, nil
	}
	return spec, "", nil
}

var formQuotes = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

// headerInt finds a header in the user's -H list (case-insensitive) and parses
// its value as an integer.
func headerInt(headers []string, name string) (int64, bool) {
	for _, h := range headers {
		n, v, ok := splitHeader(h)
		if ok && strings.EqualFold(n, name) {
			i, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err == nil {
				return i, true
			}
		}
	}
	return 0, false
}

// requestView returns the request head lines as they should be shown for the
// protocol the request actually travelled on. For HTTP/2 it converts the
// HTTP/1.1-format head into the conventional HTTP/2 text representation; for
// HTTP/1.1 the lines are returned unchanged.
func requestView(headLines []string, proto string) []string {
	if strings.Contains(proto, "2") {
		return toHTTP2View(headLines)
	}
	return headLines
}

// toHTTP2View rewrites an HTTP/1.1-format request head into the conventional
// HTTP/2 text form (as Burp / browser devtools show it): "METHOD path HTTP/2",
// lowercase header names, Host -> :authority, and hop-by-hop headers (which
// HTTP/2 forbids) removed. This mirrors how the library frames the request on an
// h2 connection.
func toHTTP2View(headLines []string) []string {
	if len(headLines) == 0 {
		return headLines
	}
	out := make([]string, 0, len(headLines)+1)
	var authority string
	if fields := strings.Fields(headLines[0]); len(fields) >= 2 {
		target := fields[1]
		if parsed, err := http2target.Parse(fields[0], target); err == nil {
			authority = parsed.Authority
			target = parsed.Path
			if target == "" {
				target = authority
			}
		}
		out = append(out, fields[0]+" "+target+" HTTP/2")
	} else {
		out = append(out, headLines[0])
	}

	var rest []string
	connectionFields := make(map[string]bool)
	for _, line := range headLines[1:] {
		name, value, ok := splitHeader(line)
		if ok && strings.EqualFold(name, "Connection") {
			for _, field := range strings.Split(value, ",") {
				connectionFields[strings.ToLower(strings.TrimSpace(field))] = true
			}
		}
	}
	for _, h := range headLines[1:] {
		name, value, ok := splitHeader(h)
		if !ok {
			continue
		}
		lower := strings.ToLower(name)
		if lower == "host" {
			if authority == "" {
				authority = value
			}
			continue
		}
		if connectionFields[lower] {
			continue
		}
		switch lower {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
			continue
		case "te":
			if !strings.EqualFold(value, "trailers") {
				continue
			}
		}
		rest = append(rest, lower+": "+value)
	}
	if authority != "" {
		out = append(out, ":authority: "+authority)
	}
	return append(out, rest...)
}

// requestBodyBytes returns the body portion (after the CRLF header terminator)
// of a raw request, or nil if there is none.
func requestBodyBytes(req []byte) []byte {
	if i := bytes.Index(req, []byte("\r\n\r\n")); i >= 0 {
		return req[i+4:]
	}
	return nil
}

// cutHeaderLine splits a header line "Name: value" into its parts, correctly
// handling HTTP/2 pseudo-headers such as ":authority: host" (which begin with a
// colon). Only the leading colon in a pseudo-header belongs to the name.
func cutHeaderLine(h string) (name, value string, ok bool) {
	start := 0
	if strings.HasPrefix(h, ":") {
		start = 1
	}
	offset := strings.IndexByte(h[start:], ':')
	if offset <= 0 {
		return "", "", false
	}
	pos := start + offset
	return strings.Trim(h[:pos], " \t"), strings.Trim(h[pos+1:], " \t"), true
}

// splitHeader splits "Name: value" (or "Name:" for removal) into its parts.
func splitHeader(h string) (name, value string, ok bool) {
	i := strings.IndexByte(h, ':')
	if i < 0 {
		return "", "", false
	}
	name = strings.TrimSpace(h[:i])
	// Preserve non-ASCII field bytes, including Unicode space characters.
	// Keep the CLI's existing trimming of ASCII whitespace.
	value = strings.Trim(h[i+1:], " \t\n\v\f\r")
	if name == "" {
		return "", "", false
	}
	return name, value, true
}

// splitCRLFLines splits a CRLF-delimited block into non-empty lines.
func splitCRLFLines(s string) []string {
	var lines []string
	for _, ln := range strings.Split(s, "\r\n") {
		if ln == "" {
			continue
		}
		lines = append(lines, ln)
	}
	return lines
}
