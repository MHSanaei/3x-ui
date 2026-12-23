package sub

import (
	"net"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// MixedProxyLinks renders the panel's copy links of a Mixed inbound.
func (p *LinkProvider) MixedProxyLinks(host string, inbound *model.Inbound) service.MixedProxyLinks {
	return p.build(host).mixedProxyLinks(inbound)
}

// mixedProxyLinks fans every account out over the endpoints a share link of the inbound
// would use: its Hosts, else its own resolved address, through a fallback master if it has one.
func (s *SubService) mixedProxyLinks(source *model.Inbound) service.MixedProxyLinks {
	projected := *source
	inbound := &projected
	s.projectThroughFallbackMaster(inbound)
	settings := s.linkSettings(inbound)
	out := service.MixedProxyLinks{Accounts: mixedProxyAccounts(settings), Endpoints: []service.MixedProxyEndpoint{}}
	hostEps, closed := s.hostEndpoints(inbound, "raw")
	if closed {
		return out
	}
	target := inbound
	if len(hostEps) > 0 {
		clone := *inbound
		injectExternalProxy(&clone, hostEps)
		target = &clone
	}
	anonymous := settings["auth"] == "noauth"
	security, _ := unmarshalStreamSettings(inbound.StreamSettings)["security"].(string)
	for _, e := range s.advertisedEndpoints(target) {
		applied := security
		if e.ForceTls != "same" {
			applied = e.ForceTls
		}
		host := strings.Trim(e.Address, "[]")
		endpoint := service.MixedProxyEndpoint{
			Address: net.JoinHostPort(host, strconv.Itoa(e.Port)),
			Links:   []service.MixedProxyLink{},
		}
		accounts := make([]*service.MixedProxyAccount, 0, len(out.Accounts)+1)
		if anonymous {
			accounts = append(accounts, nil)
		}
		for i := range out.Accounts {
			accounts = append(accounts, &out.Accounts[i])
		}
		for _, account := range accounts {
			switch strings.ToLower(applied) {
			case "tls":
				endpoint.Links = append(endpoint.Links, mixedTLSProxyLink(endpoint.Address, account))
			case "reality":
				// No proxy client speaks REALITY, so such an endpoint has nothing to copy.
			default:
				endpoint.Links = append(endpoint.Links, mixedProxyLink(host, e.Port, endpoint.Address, account))
			}
		}
		out.Endpoints = append(out.Endpoints, endpoint)
	}
	return out
}

func mixedProxyAccounts(settings map[string]any) []service.MixedProxyAccount {
	accounts := []service.MixedProxyAccount{}
	if settings["auth"] != "password" {
		return accounts
	}
	stored, _ := settings["accounts"].([]any)
	for i, entry := range stored {
		account, _ := entry.(map[string]any)
		user, hasUser := account["user"].(string)
		pass, hasPass := account["pass"].(string)
		if hasUser && hasPass {
			accounts = append(accounts, service.MixedProxyAccount{Number: i + 1, User: user, Pass: pass})
		}
	}
	return accounts
}

// mixedTLSProxyLink leaves the other formats empty: neither a SOCKS link nor Telegram's can say that
// the proxy is behind TLS.
func mixedTLSProxyLink(address string, account *service.MixedProxyAccount) service.MixedProxyLink {
	if account == nil {
		return service.MixedProxyLink{HTTP: "https://" + address}
	}
	return service.MixedProxyLink{
		Account: account.Number,
		HTTP:    "https://" + encodeURIComponent(account.User) + ":" + encodeURIComponent(account.Pass) + "@" + address,
	}
}

// mixedProxyLink escapes each credential on its own, so an @, : or # in it cannot move the
// host; host is unbracketed and address is its host:port.
func mixedProxyLink(host string, port int, address string, account *service.MixedProxyAccount) service.MixedProxyLink {
	authority := address
	telegram := "https://t.me/socks?server=" + encodeURIComponent(host) + "&port=" + strconv.Itoa(port)
	link := service.MixedProxyLink{}
	if account != nil {
		user, pass := encodeURIComponent(account.User), encodeURIComponent(account.Pass)
		authority = user + ":" + pass + "@" + address
		telegram += "&user=" + user + "&pass=" + pass
		link.Account = account.Number
		if !strings.Contains(host+account.User+account.Pass, ":") {
			link.Plain = host + ":" + strconv.Itoa(port) + ":" + account.User + ":" + account.Pass
		}
	}
	link.Socks5 = "socks5://" + authority
	link.Socks5h = "socks5h://" + authority
	link.HTTP = "http://" + authority
	link.Telegram = telegram
	return link
}
