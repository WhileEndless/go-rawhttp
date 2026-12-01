package http2target

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/WhileEndless/go-rawhttp/internal/proxytunnel"
)

// Target holds the pseudo-header values supplied by the request target.
type Target struct {
	Path, Scheme, Authority string
}

// Parse preserves relative targets and extracts the fields of absolute
// HTTP URLs and classic CONNECT authorities.
func Parse(method, target string) (Target, error) {
	if method == http.MethodConnect {
		authority, err := proxytunnel.Authority(target)
		return Target{Authority: authority}, err
	}
	scheme, _, absolute := strings.Cut(target, "://")
	if !absolute || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return Target{Path: target}, nil
	}
	u, err := url.ParseRequestURI(target)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(target, "#") {
		return Target{}, errors.New("invalid absolute HTTP request target")
	}
	path := u.RequestURI()
	if method == http.MethodOptions && u.Path == "" && u.RawQuery == "" && !u.ForceQuery {
		path = "*"
	}
	return Target{Path: path, Scheme: u.Scheme, Authority: u.Host}, nil
}
