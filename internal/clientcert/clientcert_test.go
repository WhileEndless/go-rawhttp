package clientcert

import (
	"crypto/tls"
	"testing"
)

func TestPrepareRenegotiation(t *testing.T) {
	for _, prior := range []tls.RenegotiationSupport{tls.RenegotiateNever, tls.RenegotiateOnceAsClient} {
		base := &tls.Config{Renegotiation: prior}
		got, err := Prepare(base, Options{Renegotiation: tls.RenegotiateFreelyAsClient})
		if err != nil {
			t.Fatal(err)
		}
		want := prior
		if prior == tls.RenegotiateNever {
			want = tls.RenegotiateFreelyAsClient
		}
		if got.Renegotiation != want || base.Renegotiation != prior {
			t.Fatalf("prepared %d, caller %d, want %d and %d", got.Renegotiation, base.Renegotiation, want, prior)
		}
	}
}
