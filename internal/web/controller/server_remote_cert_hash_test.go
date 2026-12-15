package controller

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// An outbound dials its address but sends its serverName as SNI. A server that picks its
// certificate by SNI (a self-signed cert behind a fake SNI) must be pinned on that one.
func TestGetRemoteCertHashSendsSNISeparateFromDialAddress(t *testing.T) {
	certFile, keyFile := writeLoadableKeyPair(t)
	sniCert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = &tls.Config{GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hello.ServerName == "pinned.test" {
			return &sniCert, nil
		}
		return nil, nil
	}}
	srv.StartTLS()
	defer srv.Close()
	dialAddr := strings.TrimPrefix(srv.URL, "https://")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/getRemoteCertHash", (&ServerController{}).getRemoteCertHash)
	hashOf := func(der []byte) string {
		sum := sha256.Sum256(der)
		return hex.EncodeToString(sum[:])
	}

	for _, tc := range []struct {
		name, sni, want string
	}{
		{"sni names the certificate", "pinned.test", hashOf(sniCert.Certificate[0])},
		{"no sni keeps the dial host", "", hashOf(srv.Certificate().Raw)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"server": {dialAddr}, "sni": {tc.sni}, "allowPrivate": {"true"}}
			req := httptest.NewRequest(http.MethodPost, "/getRemoteCertHash", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			var resp struct {
				Success bool     `json:"success"`
				Msg     string   `json:"msg"`
				Obj     []string `json:"obj"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode %s: %v", w.Body.String(), err)
			}
			if !resp.Success || !slices.Equal(resp.Obj, []string{tc.want}) {
				t.Fatalf("response = %+v, want hashes [%s]", resp, tc.want)
			}
		})
	}
}
