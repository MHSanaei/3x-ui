package controller

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// maxSubscriptionBodySize caps the loopback response so a misconfigured
// listener cannot exhaust panel memory.
const maxSubscriptionBodySize = 8 << 20

// subscriptionDownloadTimeout bounds the whole loopback round trip.
const subscriptionDownloadTimeout = 15 * time.Second

var (
	errSubscriptionJSONDisabled  = errors.New("json subscription is disabled")
	errSubscriptionClashDisabled = errors.New("clash subscription is disabled")
)

// subscriptionFormat names the payload variants the panel offers for download.
type subscriptionFormat string

const (
	subscriptionFormatStandard subscriptionFormat = "standard"
	subscriptionFormatJSON     subscriptionFormat = "json"
	subscriptionFormatClash    subscriptionFormat = "clash"
)

// subscriptionPayload carries the rendered body back to the browser.
type subscriptionPayload struct {
	Content     string `json:"content" example:"c3Vic2NyaXB0aW9u"`
	ContentType string `json:"contentType" example:"text/plain; charset=utf-8"`
}

// downloadSubscription renders a subscription payload through the panel origin,
// keeping same-origin access and letting the listener stay closed to the internet.
func (a *ClientController) downloadSubscription(c *gin.Context) {
	subId := c.Param("subId")
	if !service.SubIDValid(subId) {
		jsonMsg(c, "", errors.New("invalid subscription id"))
		return
	}

	format := subscriptionFormat(
		strings.ToLower(strings.TrimSpace(c.DefaultQuery("format", string(subscriptionFormatStandard)))),
	)
	path, err := a.subscriptionPath(format)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	payload, contentType, err := a.fetchSubscriptionPayload(c, subId, format, path)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	jsonObj(c, subscriptionPayload{Content: payload, ContentType: contentType}, nil)
}

// subscriptionPath maps a download format onto the configured listener path.
func (a *ClientController) subscriptionPath(format subscriptionFormat) (string, error) {
	switch format {
	case subscriptionFormatStandard:
		return a.settingService.GetSubPath()
	case subscriptionFormatJSON:
		enabled, err := a.settingService.GetSubJsonEnable()
		if err != nil {
			return "", err
		}
		if !enabled {
			return "", errSubscriptionJSONDisabled
		}
		return a.settingService.GetSubJsonPath()
	case subscriptionFormatClash:
		enabled, err := a.settingService.GetSubClashEnable()
		if err != nil {
			return "", err
		}
		if !enabled {
			return "", errSubscriptionClashDisabled
		}
		return a.settingService.GetSubClashPath()
	default:
		return "", fmt.Errorf("unsupported subscription format: %s", format)
	}
}

// subscriptionConfiguredURI returns the operator's advertised URI for format.
func (a *ClientController) subscriptionConfiguredURI(format subscriptionFormat) (string, error) {
	switch format {
	case subscriptionFormatJSON:
		return a.settingService.GetSubJsonURI()
	case subscriptionFormatClash:
		return a.settingService.GetSubClashURI()
	default:
		return a.settingService.GetSubURI()
	}
}

// fetchSubscriptionPayload performs the loopback request. The Host header carries
// the published subscription host so generated links use the operator's URI.
func (a *ClientController) fetchSubscriptionPayload(c *gin.Context, subId string, format subscriptionFormat, path string) (string, string, error) {
	advertisedURL, err := url.Parse(a.settingService.BuildSubURIBase(resolveHost(c)))
	if err != nil {
		return "", "", err
	}
	configuredURI, err := a.subscriptionConfiguredURI(format)
	if err != nil {
		return "", "", err
	}
	if configuredURI = strings.TrimSpace(configuredURI); configuredURI != "" {
		if parsed, parseErr := url.Parse(configuredURI); parseErr == nil && parsed.Host != "" {
			advertisedURL.Host = parsed.Host
		}
	}

	listen, err := a.settingService.GetSubListen()
	if err != nil {
		return "", "", err
	}
	port, err := a.settingService.GetSubPort()
	if err != nil {
		return "", "", err
	}
	if listen == "" || listen == "0.0.0.0" || listen == "::" {
		listen = "127.0.0.1"
	}

	target := url.URL{
		Scheme: advertisedURL.Scheme,
		Host:   net.JoinHostPort(listen, strconv.Itoa(port)),
		Path:   "/" + strings.Trim(path, "/") + "/" + subId,
	}

	client, err := a.subscriptionLoopbackClient(advertisedURL)
	if err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		return "", "", err
	}
	req.Host = advertisedURL.Host
	// The listener renders an HTML page for a browser Accept header and reports
	// usage metadata for format=info, so ask for the payload itself.
	req.Header.Set("Accept", "text/plain, application/json, application/yaml, */*")
	req.Header.Set("User-Agent", "3x-ui-panel")

	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionBodySize+1))
	if err != nil {
		return "", "", err
	}
	if len(body) > maxSubscriptionBodySize {
		return "", "", fmt.Errorf("subscription payload exceeds %d bytes", maxSubscriptionBodySize)
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("subscription listener returned %s", resp.Status)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "text/plain; charset=utf-8"
	}
	return string(body), contentType, nil
}

// subscriptionLoopbackClient pins TLS verification to the advertised hostname
// rather than the loopback address, using the listener's own certificate.
func (a *ClientController) subscriptionLoopbackClient(advertised *url.URL) (*http.Client, error) {
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}
	if advertised.Scheme == "https" {
		certFile, err := a.settingService.GetSubCertFile()
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if certFile != "" {
			pem, err := os.ReadFile(certFile)
			if err != nil {
				return nil, err
			}
			if !roots.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("no certificates found in %s", certFile)
			}
		}
		transport.TLSClientConfig = &tls.Config{
			RootCAs:    roots,
			ServerName: advertised.Hostname(),
			MinVersion: tls.VersionTLS12,
		}
	}
	return &http.Client{Transport: transport, Timeout: subscriptionDownloadTimeout}, nil
}
