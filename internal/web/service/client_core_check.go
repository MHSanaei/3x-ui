package service

import (
	"errors"
	"strings"

	"github.com/xtls/xray-core/common/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// clientCoreError says why the core cannot make a user of a client. It refuses its whole config over one,
// so a save refuses a new one and a config leaves a stored one out.
func clientCoreError(protocol model.Protocol, ssMethod, id, password string) error {
	switch protocol {
	case model.VLESS, model.VMESS:
		_, err := uuid.ParseString(id)
		return err
	case model.Shadowsocks:
		if !validShadowsocksClientKey(ssMethod, password) {
			return errors.New("the password does not fit the encryption method")
		}
	}
	return nil
}

// knownFlow is xray.VLESSFlow with a warning when it takes a flow away.
func knownFlow(tag, email, stored string) string {
	flow := xray.VLESSFlow(stored)
	if flow == "" && stored != "" {
		logger.Warningf("Inbound %q: client %q runs without its flow %q, which Xray-core does not know", tag, email, stored)
	}
	return flow
}

func warnClientLeftOut(tag, email string, err error) {
	logger.Warningf("Inbound %q: leaving out client %q, which Xray-core cannot read: %v", tag, email, err)
}

// keepReadableVlessFields drops from a client's stored settings what the core refuses beside a good ID.
func keepReadableVlessFields(tag, email string, client map[string]any) {
	flow, _ := client["flow"].(string)
	if known := knownFlow(tag, email, flow); known != "" {
		client["flow"] = known
	} else {
		delete(client, "flow")
	}
	reverse, _ := client["reverse"].(map[string]any)
	if tag, _ := reverse["tag"].(string); strings.TrimSpace(tag) == "" {
		delete(client, "reverse")
	}
}

// checkNewClientID judges an ID that is new to the panel. A stored one is left to the config, so that its
// client can still be disabled or repaired.
func checkNewClientID(protocol model.Protocol, client model.Client) error {
	if protocol != model.VLESS && protocol != model.VMESS {
		return nil
	}
	if err := clientCoreError(protocol, "", client.ID, ""); err != nil {
		return common.NewErrorf("client %q: %v", client.Email, err)
	}
	return nil
}

func checkNewClientFlow(protocol model.Protocol, client model.Client) error {
	if protocol != model.VLESS || client.Flow == "" || xray.VLESSFlow(client.Flow) != "" {
		return nil
	}
	return common.NewErrorf("client %q: unknown flow %q", client.Email, client.Flow)
}

// validateNewClient takes a client whose flow is already cleared where its inbound uses none. An older
// master may push an unknown flow, which the config leaves out.
func (s *ClientService) validateNewClient(protocol model.Protocol, client model.Client) error {
	if err := validateNewClientCredentials(protocol, client); err != nil || s.FromNodeSync {
		return err
	}
	return checkNewClientFlow(protocol, client)
}

func validateNewClientCredentials(protocol model.Protocol, client model.Client) error {
	if err := validateClientRequiredCredentials(protocol, client); err != nil {
		return err
	}
	return checkNewClientID(protocol, client)
}

// checkShadowsocksPassword wants the password an older cipher takes from the client. The keys of a 2022
// cipher are made by the save.
func checkShadowsocksPassword(method string, client model.Client) error {
	if client.Password != "" || shadowsocksKeyBytes(method) > 0 {
		return nil
	}
	return common.NewErrorf("client %q: the password is empty", client.Email)
}
