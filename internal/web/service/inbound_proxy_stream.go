package service

import (
	"encoding/json"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

// lastReleaseWithoutProxyStream is the newest panel that empties the stream of the HTTP or Mixed
// inbound it is sent, and so serves one meant for TLS in clear text.
const lastReleaseWithoutProxyStream = "v3.13.0"

func isProxyInbound(protocol model.Protocol) bool {
	return protocol == model.HTTP || protocol == model.Mixed
}

func streamField(stream map[string]any, key string) string {
	value, _ := stream[key].(string)
	return strings.ToLower(value)
}

// proxyStream reduces a stream to what an HTTP or Mixed inbound takes, TLS and socket options over
// plain TCP. Any other secure stream is left for validateProxyStream to refuse, not stripped.
func proxyStream(streamSettings string) string {
	if strings.TrimSpace(streamSettings) == "" {
		return ""
	}
	var stream map[string]any
	if json.Unmarshal([]byte(streamSettings), &stream) != nil {
		return streamSettings
	}
	network, security := streamField(stream, "network"), streamField(stream, "security")
	kept := map[string]any{"network": "tcp", "security": "none"}
	switch {
	case security == "tls" && (network == "" || network == "tcp"):
		kept["security"] = "tls"
		if settings := stream["tlsSettings"]; settings != nil {
			kept["tlsSettings"] = settings
		}
	case security != "" && security != "none":
		return streamSettings
	}
	if sockopt, _ := stream["sockopt"].(map[string]any); len(sockopt) > 0 {
		kept["sockopt"] = sockopt
	}
	if kept["security"] == "none" && kept["sockopt"] == nil {
		return ""
	}
	out, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return streamSettings
	}
	return string(out)
}

func validateProxyStream(inbound *model.Inbound) error {
	if !isProxyInbound(inbound.Protocol) || inbound.StreamSettings == "" {
		return nil
	}
	var stream map[string]any
	if json.Unmarshal([]byte(inbound.StreamSettings), &stream) == nil && streamField(stream, "network") == "tcp" {
		if security := streamField(stream, "security"); security == "none" || security == "tls" {
			return nil
		}
	}
	return wirecodec.WithInboundConfigRejection(
		common.NewErrorf("%s inbounds support only TLS over plain TCP", inbound.Protocol), wirecodec.InboundValidationFailed)
}

func checkNodeKeepsProxyStream(db *gorm.DB, inbound *model.Inbound) error {
	if inbound.NodeID == nil || !isProxyInbound(inbound.Protocol) || inbound.StreamSettings == "" {
		return nil
	}
	return checkNodePanel(db, *inbound.NodeID, lastReleaseWithoutProxyStream, func(cmp int) bool { return cmp > 0 },
		"TLS and socket options on "+string(inbound.Protocol)+" inbounds need a panel newer than "+lastReleaseWithoutProxyStream)
}
