package proxytunnel

import (
	"encoding/base64"
	"maps"
	"slices"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
	"golang.org/x/net/http/httpguts"
)

// BuildRequest serializes the HTTP/1.1 request used to open a tunnel.
func BuildRequest(target string, headers map[string]string, username, password string, keepAlive bool) (string, error) {
	authority, err := Authority(target)
	if err != nil {
		return "", err
	}

	keys := slices.Sorted(maps.Keys(headers))
	hasHost, hasConnection, hasContentLength := false, false, false
	hasAuthorization := username != ""
	for _, key := range keys {
		value := headers[key]
		if !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			return "", rawerrors.NewValidationError("invalid CONNECT proxy header name or value")
		}
		switch strings.ToLower(key) {
		case "host":
			if hasHost || !strings.EqualFold(strings.Trim(value, " \t"), authority) {
				return "", rawerrors.NewValidationError("CONNECT Host must appear once and match the tunnel authority")
			}
			hasHost = true
		case "connection":
			hasConnection = true
		case "proxy-authorization":
			if hasAuthorization {
				return "", rawerrors.NewValidationError("conflicting CONNECT proxy credentials")
			}
			hasAuthorization = true
		case "content-length":
			length := strings.Trim(value, " \t")
			if hasContentLength || length == "" || strings.Trim(length, "0") != "" {
				return "", rawerrors.NewValidationError("CONNECT Content-Length must occur once and indicate zero bytes")
			}
			hasContentLength = true
		case "transfer-encoding", "trailer":
			return "", rawerrors.NewValidationError("CONNECT proxy requests cannot have a transfer coding or trailers")
		}
	}

	var request strings.Builder
	request.WriteString("CONNECT " + authority + " HTTP/1.1\r\n")
	if !hasHost {
		request.WriteString("Host: " + authority + "\r\n")
	}
	if keepAlive && !hasConnection {
		request.WriteString("Connection: keep-alive\r\n")
	}
	for _, key := range keys {
		request.WriteString(key)
		request.WriteString(": ")
		request.WriteString(headers[key])
		request.WriteString("\r\n")
	}
	if username != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		request.WriteString("Proxy-Authorization: Basic " + auth + "\r\n")
	}
	request.WriteString("\r\n")
	return request.String(), nil
}
