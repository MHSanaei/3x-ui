package smproxy

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
)

func TestSMProxyHeadersBoundaries(t *testing.T) {
	for _, raw := range []string{`{}`, `[{"name":"Content-Length","value":"3"}]`, `[{"name":"X-Hwid-Limit","value":"false"}]`, `[{"name":"Subscription-Userinfo","value":"total=1"}]`, `[{"name":"s-dns","value":"on\r\nSet-Cookie: x"}]`, `[{"name":"s-dns","value":"on"},{"name":"S-DNS","value":"off"}]`, "[", strings.Repeat("x", 65537)} {
		if _, err := ParseHeaders(raw); err == nil {
			t.Errorf("invalid headers accepted: %.70q", raw)
		}
	}
	headers, err := ParseHeaders(`[{"name":"announce","value":"Привет\nДве строки"},{"name":"s-hide-protocol","value":"0"},{"name":"s-dns","value":""}]`)
	if err != nil {
		t.Fatal(err)
	}
	dst := http.Header{}
	Apply(dst, headers)
	text, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dst.Get("announce"), "base64:"))
	if err != nil || string(text) != "Привет\nДве строки" {
		t.Fatal("announcement lost")
	}
	if _, ok := dst[http.CanonicalHeaderKey("s-dns")]; !ok {
		t.Fatal("explicit empty discarded")
	}
}
