package sub

import (
	"cmp"
	"context"
	"encoding/base64"
	"net/url"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// externalLinkEntry is one client × external-link row resolved for a request.
// Active applies the owning client's enabled and expiry state.
type externalLinkEntry struct {
	Kind       string
	Value      string
	Remark     string
	NamePrefix string
	Email      string
	Enable     bool
	Active     bool
}

// expandedLink is a single share link contributed by an entry, with the display
// name to use (empty → keep the link's own remark / fall back to the email).
type expandedLink struct {
	Link        string
	Name        string
	Description string
}

// getClientExternalLinksBySubId returns active rows with owner state attached.
// Consumers keep inactive owners as metadata but omit their link values.
func (s *SubService) getClientExternalLinksBySubId(subId string) ([]externalLinkEntry, error) {
	if strings.TrimSpace(subId) == "" {
		return nil, nil
	}
	db := s.db()
	var recs []model.ClientRecord
	if err := db.Where("sub_id = ?", subId).Find(&recs).Error; err != nil {
		if ctxErr := s.contextErr(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	clientIds := make([]int, 0, len(recs))
	byId := make(map[int]model.ClientRecord, len(recs))
	for _, rec := range recs {
		clientIds = append(clientIds, rec.Id)
		byId[rec.Id] = rec
	}

	var rows []model.ClientExternalLink
	now := time.Now().UnixMilli()
	if err := db.Where("client_id IN ?", clientIds).
		Where("(enable IS NULL OR enable = ?)", true).
		Where("(expiry_time IS NULL OR expiry_time <= 0 OR expiry_time > ?)", now).
		Order("client_id ASC, sort_index ASC, id ASC").
		Find(&rows).Error; err != nil {
		if ctxErr := s.contextErr(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}

	out := make([]externalLinkEntry, 0, len(rows))
	for _, r := range rows {
		rec := byId[r.ClientId]
		s.fetchObservation.add(service.SubscriptionFetchIdentity{
			ClientID: rec.Id, Email: rec.Email, SubID: rec.SubID, Revision: rec.SnapshotRevision,
		})
		out = append(out, externalLinkEntry{
			Kind:       r.Kind,
			Value:      r.Value,
			Remark:     r.Remark,
			NamePrefix: r.NamePrefix,
			Email:      rec.Email,
			Enable:     rec.Enable,
			Active:     rec.Enable && (rec.ExpiryTime <= 0 || rec.ExpiryTime > now),
		})
	}
	return out, nil
}

// expandEntry turns one entry into the concrete share links it contributes.
// Names are never blank, so Clash/JSON do not fall back to the client email.
func expandEntry(e externalLinkEntry) []expandedLink {
	return expandEntryContext(context.Background(), e)
}

func expandEntryContext(ctx context.Context, e externalLinkEntry) []expandedLink {
	if e.Kind == model.ExternalLinkKindSubscription {
		res := fetchSubscriptionLinksContext(ctx, e.Value)
		out := make([]expandedLink, 0, len(res.links))
		for _, l := range res.links {
			out = append(out, newExpandedLink(l, "", e.NamePrefix, e.Email))
		}
		return out
	}
	return []expandedLink{newExpandedLink(e.Value, e.Remark, "", e.Email)}
}

// newExpandedLink splits the description off before prefixing, so a label that is only
// a description still gets a name.
func newExpandedLink(rawLink, remark, prefix, email string) expandedLink {
	name, description := splitServerDescription(cmp.Or(strings.TrimSpace(remark), linkDisplayName(rawLink)))
	if name == "" && description != "" {
		ownName, _ := splitServerDescription(linkDisplayName(rawLink))
		name = cmp.Or(ownName, email)
	}
	return expandedLink{
		Link:        rawLink,
		Name:        prefixedLinkName(name, prefix, email),
		Description: cmp.Or(description, vmessServerDescription(rawLink)),
	}
}

// decodeVmessLink returns the JSON object a vmess:// link carries, or nil.
func decodeVmessLink(rawLink string) map[string]any {
	b64, ok := strings.CutPrefix(strings.TrimSpace(rawLink), "vmess://")
	if !ok {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(padBase64Sub(b64))
	if err != nil {
		raw, err = base64.RawURLEncoding.DecodeString(strings.TrimRight(b64, "="))
	}
	if err != nil {
		return nil
	}
	var j map[string]any
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil
	}
	return j
}

// vmessServerDescription reads the key Happ documents for VMess, which has no fragment.
func vmessServerDescription(rawLink string) string {
	description, _ := decodeVmessLink(rawLink)["serverDescription"].(string)
	return description
}

// linkDisplayName extracts the human-readable name already carried by a share
// link: vmess JSON `ps`, or the URL #fragment for every other scheme.
func linkDisplayName(rawLink string) string {
	rawLink = strings.TrimSpace(rawLink)
	if rawLink == "" {
		return ""
	}
	if strings.HasPrefix(rawLink, "vmess://") {
		ps, _ := decodeVmessLink(rawLink)["ps"].(string)
		return strings.TrimSpace(ps)
	}
	if i := strings.IndexByte(rawLink, '#'); i >= 0 && i+1 < len(rawLink) {
		frag := rawLink[i+1:]
		if decoded, err := url.PathUnescape(frag); err == nil {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(frag)
	}
	return ""
}

// prefixedLinkName falls back to the client email so a prefixed row never
// renders as the bare prefix when the link carries no name of its own.
func prefixedLinkName(displayName, prefix, fallback string) string {
	if strings.TrimSpace(prefix) == "" {
		return displayName
	}
	name := displayName
	if name == "" {
		name = strings.TrimSpace(fallback)
	}
	return prefix + name
}

// applyRemarkToLink rewrites only the display name and description of a link: vmess keeps
// them in the JSON `ps` and `serverDescription`, every other scheme in the URL #fragment.
func applyRemarkToLink(rawLink, remark string) string {
	rawLink = strings.TrimSpace(rawLink)
	if remark == "" {
		return rawLink
	}
	if strings.HasPrefix(rawLink, "vmess://") {
		return applyVmessRemark(rawLink, remark)
	}
	if i := strings.IndexByte(rawLink, '#'); i >= 0 {
		rawLink = rawLink[:i]
	}
	return rawLink + "#" + escapeLinkFragment(remark, url.PathEscape)
}

func applyVmessRemark(rawLink, remark string) string {
	j := decodeVmessLink(rawLink)
	if j == nil {
		return rawLink
	}
	name, description := splitServerDescription(remark)
	j["ps"] = name
	if description != "" {
		j["serverDescription"] = description
	}
	nb, err := json.Marshal(j)
	if err != nil {
		return rawLink
	}
	return "vmess://" + base64.StdEncoding.EncodeToString(nb)
}

func padBase64Sub(s string) string {
	for len(s)%4 != 0 {
		s += "="
	}
	return s
}

// parsedExternalOutbound turns a pasted share link into a structured Xray
// outbound (tagged "proxy") for the JSON subscription. Returns nil when the
// link can't be parsed — the caller skips it.
func parsedExternalOutbound(rawLink string) json_util.RawMessage {
	ob := parseExternalLink(rawLink)
	if ob == nil {
		return nil
	}
	ob["tag"] = "proxy"
	// Compact: the response is indented once at the end, and each extra pass costs per level.
	b, err := json.Marshal(ob)
	if err != nil {
		return nil
	}
	return b
}

// parseExternalLink parses a share link into the Xray outbound wire shape
// (map), or nil if unsupported/invalid.
func parseExternalLink(rawLink string) map[string]any {
	res, err := link.ParseLink(strings.TrimSpace(rawLink))
	if err != nil || res == nil || res.Outbound == nil {
		return nil
	}
	return map[string]any(res.Outbound)
}
