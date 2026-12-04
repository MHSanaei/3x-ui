package sub

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// genMasqueLink renders v2rayNG's masque:// form. Its userinfo is a WARP private key, so
// a panel client's Basic credentials ride the headers param and the userinfo stays empty.
func (s *SubService) genMasqueLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.MASQUE {
		return ""
	}
	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	params := map[string]string{"type": "masque"}
	applyShareTLSParams(stream, params)
	if server, ok := stream["masqueSettings"].(map[string]any); ok {
		if path, _ := server["path"].(string); path != "" {
			params["path"] = path
		}
	}
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	credentials := base64.StdEncoding.EncodeToString([]byte(client.Email + ":" + client.Password))
	headers, _ := json.Marshal(map[string]string{"Authorization": "Basic " + credentials})
	params["headers"] = string(headers)

	endpoints := s.advertisedEndpoints(inbound)
	links := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if endpoint.Address == "" || endpoint.Port == 0 {
			continue
		}
		endpointParams := cloneStringMap(params)
		applyEndpointTLSParams(endpoint, endpointParams, "tls")
		applyEndpointFinalMask(endpoint, endpointParams)
		applyEndpointAllowInsecure(endpoint, endpointParams, "tls")
		endpointParams["alpn"] = masqueDialALPN(endpointParams["alpn"])
		remark := s.endpointRemark(inbound, email, endpoint.ep, "masque")
		if !s.omitServerDescription {
			remark = appendHappServerDescription(remark, endpoint.ServerDescription)
		}
		links = append(links, masqueLink(joinHostPort(endpoint.Address, endpoint.Port), endpointParams, remark))
	}
	return strings.Join(links, "\n")
}

// masqueDialALPN names the one protocol the core dials: HTTP/2 only when h2 is offered
// without h3. v2rayNG drops a masque link whose alpn is anything but exactly h2 or h3.
func masqueDialALPN(offered string) string {
	protocols := strings.FieldsFunc(offered, func(r rune) bool { return r == ',' || r == ' ' })
	if slices.Contains(protocols, "h2") && !slices.Contains(protocols, "h3") {
		return "h2"
	}
	return "h3"
}

// masqueLink writes query spaces as %20: v2rayNG decodes a "+" as a literal plus, which
// would turn the "Basic <credentials>" header into one the server cannot read.
func masqueLink(hostPort string, params map[string]string, remark string) string {
	query := strings.ReplaceAll(buildLinkWithParams("", params, ""), "+", "%20")
	link := "masque://" + hostPort + query
	if remark != "" {
		link += "#" + escapeLinkFragment(remark, encodeURIComponent)
	}
	return link
}
