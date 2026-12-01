package render

import (
	"regexp"
	"testing"
)

func TestHeaderColorPreservesVisibleText(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, line := range []string{
		"Set-Cookie:id=;Path=/; HttpOnly",
		"Set-Cookie:\t id=two;  Expires=Wed, 09 Jun 2027 10:18:14 GMT;\tPath=/account",
		"Cookie: a=one;b=;  c=three ",
		"X-Tag:", "X-Tag:  value", "Authorization:   Basic token", ":authority: host",
	} {
		colored := ColorizeHeaderLine(line, Painter{On: true})
		if got := sgr.ReplaceAllString(colored, ""); got != line {
			t.Errorf("rendered %q, want %q", got, line)
		}
	}
}

func TestRenderedLinesRemovePeerControls(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, format := range []func(string, Painter) string{ColorizeStatusLine, ColorizeHeaderLine, ColorizeRequestStartLine} {
		for _, enabled := range []bool{false, true} {
			got := format("HTTP/1.1 200 X:\t\x1b\a\r\n\u009b\xffé", Painter{On: enabled})
			if plain := sgr.ReplaceAllString(got, ""); plain != "HTTP/1.1 200 X:\t�é" {
				t.Errorf("unexpected display %q", got)
			}
		}
	}
	if got := Sanitize("a\nb\t\u009bc"); got != "a\nb\tc" {
		t.Errorf("multiline display %q", got)
	}
}

func TestBinarySummaryFiltersContentType(t *testing.T) {
	got := BinarySummary([]byte{0}, "application/x-\u009b\x1b\ntest", Painter{})
	want := "[1 bytes of application/x-test binary data not shown]\nuse --print-binary to print it raw, or -o <file> to save it\n"
	if got != want {
		t.Errorf("summary %q", got)
	}
}
