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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// maxSubscriptionBodySize caps the loopback response so a misconfigured
// listener cannot exhaust panel memory.
const maxSubscriptionBodySize = 8 << 20

// subscriptionDownloadTimeout bounds the whole loopback round trip.
const subscriptionDownloadTimeout = 15 * time.Second

// subscriptionIDPattern bounds what may be interpolated into the loopback path.
// Generated ids are 16 lower-case alphanumerics; the wider pattern keeps
// hand-issued ids working while still excluding path separators.
var subscriptionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9]{1,32}$`)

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
	Content     string `json:"content"`
	ContentType string `json:"contentType"`
}

// downloadSubscription renders a subscription payload through the panel origin.
//
// The panel used to fetch subURI straight from the browser, which cannot work in
// the default setup: the subscription listener has no certificate of its own
// while the panel is served over HTTPS, so the browser blocks the request as
// mixed content before it leaves the page. The subscription port is a different
// origin from the panel as well. Proxying here keeps the request same-origin and
// lets the subscription listener stay closed to the internet.
func (a *ClientController) downloadSubscription(c *gin.Context) {
	subId := c.Param("subId")
	if !subscriptionIDPattern.MatchString(subId) {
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

	payload, contentType, err := a.fetchSubscriptionPayload(c, subId, path)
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

// fetchSubscriptionPayload performs the loopback request. The Host header carries
// the advertised subscription host so the generated links point at the address
// the operator published rather than at the loopback one.
func (a *ClientController) fetchSubscriptionPayload(c *gin.Context, subId, path string) (string, string, error) {
	advertised := a.settingService.BuildSubURIBase(resolveHost(c))
	advertisedURL, err := url.Parse(advertised)
	if err != nil {
		return "", "", err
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionBodySize))
	if err != nil {
		return "", "", err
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

// subscriptionLoopbackClient builds the client for the process-local request.
// The listener certificate is issued for the advertised host rather than for the
// loopback address, so verification is pinned to that host instead of skipped.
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
