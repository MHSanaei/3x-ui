package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// MixedProxyLinks is what the inbound info window copies for a Mixed (SOCKS/HTTP) inbound.
type MixedProxyLinks struct {
	Accounts  []MixedProxyAccount  `json:"accounts"`
	Endpoints []MixedProxyEndpoint `json:"endpoints"`
}

// MixedProxyAccount is one usable settings.accounts entry; Number is its 1-based position
// there, so a malformed entry skipped before it leaves the numbering of the editor intact.
type MixedProxyAccount struct {
	Number int    `json:"number" example:"1"`
	User   string `json:"user" example:"alice"`
	Pass   string `json:"pass" example:"example@pass"`
}

// MixedProxyEndpoint is one address the subscription advertises for the inbound, written
// host:port with an IPv6 host in brackets.
type MixedProxyEndpoint struct {
	Address string           `json:"address" example:"proxy.example.com:8080"`
	Links   []MixedProxyLink `json:"links"`
}

// MixedProxyLink is one account's copy formats on an endpoint; Account 0 is the anonymous
// set of a noauth inbound. Plain is "" when a colon would make it ambiguous; behind TLS only HTTP is set.
type MixedProxyLink struct {
	Account  int    `json:"account" example:"1"`
	Socks5   string `json:"socks5" example:"socks5://alice:example%40pass@proxy.example.com:8080"`
	Socks5h  string `json:"socks5h" example:"socks5h://alice:example%40pass@proxy.example.com:8080"`
	HTTP     string `json:"http" example:"http://alice:example%40pass@proxy.example.com:8080"`
	Telegram string `json:"telegram" example:"https://t.me/socks?server=proxy.example.com&port=8080&user=alice&pass=example%40pass"`
	Plain    string `json:"plain" example:"proxy.example.com:8080:alice:example@pass"`
}

// MixedProxyLinkProvider renders a Mixed inbound's links over the subscription's endpoints.
type MixedProxyLinkProvider interface {
	MixedProxyLinks(host string, inbound *model.Inbound) MixedProxyLinks
}

// GetMixedProxyLinks renders the copy links of one of the user's Mixed inbounds.
func (s *InboundService) GetMixedProxyLinks(host string, userId, inboundId int) (*MixedProxyLinks, error) {
	provider, ok := subLinkProvider().(MixedProxyLinkProvider)
	if !ok {
		return nil, common.NewError("mixed proxy link provider not registered")
	}
	inbound := &model.Inbound{}
	if err := database.GetDB().Where("user_id = ?", userId).First(inbound, inboundId).Error; err != nil {
		return nil, err
	}
	if inbound.Protocol != model.Mixed {
		return nil, common.NewErrorf("inbound %d is not a Mixed proxy", inboundId)
	}
	links := provider.MixedProxyLinks(host, inbound)
	return &links, nil
}
