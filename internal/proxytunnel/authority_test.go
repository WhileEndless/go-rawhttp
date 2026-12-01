package proxytunnel

import "testing"

func TestAuthority(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"origin.test:443", "origin.test:443"},
		{"bücher.example:443", "xn--bcher-kva.example:443"},
		{"[2001:db8::1]:443", "[2001:db8::1]:443"},
		{"invalid name:443", ""},
		{":443", ""},
		{"origin.test:65536", ""},
	} {
		got, err := Authority(tc.input)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("Authority(%q)=%q, %v, want %q", tc.input, got, err, tc.want)
		}
	}
}
