package responsebody

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	rawerrors "github.com/WhileEndless/go-rawhttp/pkg/errors"
)

var ErrLength = errors.New("invalid or mismatched response Content-Length")

func LengthError(message string, cause error) error {
	if cause != nil {
		cause = errors.Join(ErrLength, cause)
	} else {
		cause = ErrLength
	}
	return rawerrors.NewProtocolError(message, cause)
}

// ContentLength parses response field values into a single decimal length.
// An absent field returns an empty string. Keep digits until the caller
// applies its framing policy so large metadata values cannot overflow.
func ContentLength(values []string) (string, error) {
	var length string
	for _, line := range values {
		for part := range strings.SplitSeq(line, ",") {
			value := strings.Trim(part, " \t")
			if value == "" || strings.Trim(value, "0123456789") != "" {
				return "", fmt.Errorf("invalid Content-Length %q", value)
			}
			value = strings.TrimLeft(value, "0")
			if value == "" {
				value = "0"
			}
			if length != "" && length != value {
				return "", fmt.Errorf("conflicting Content-Length values")
			}
			length = value
		}
	}
	return length, nil
}

// LengthMismatch reports an excess immediately. A shortfall is conclusive
// only after the protocol's independent end-of-body signal.
func LengthMismatch(protocol, expected string, received int64, complete bool) error {
	if expected == "" {
		return nil
	}
	actual := strconv.FormatInt(received, 10)
	exceeded := len(actual) > len(expected) || len(actual) == len(expected) && actual > expected
	if !exceeded && (!complete || actual == expected) {
		return nil
	}
	var cause error
	if !exceeded {
		cause = io.ErrUnexpectedEOF
	}
	return LengthError(fmt.Sprintf("%s response body has %s bytes, expected %s", protocol, actual, expected), cause)
}
