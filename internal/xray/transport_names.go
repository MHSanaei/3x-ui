package xray

import (
	"errors"
	"strings"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/raw"
	"github.com/xtls/xray-core/transport/internet/splithttp"
)

// protocolNamesEveryCoreReads undoes the 26.12.22 rename (#7582) in what a hot apply sends:
// that core still reads the old names, and a core before it has no "raw" or "xhttp".
var protocolNamesEveryCoreReads = map[string]string{"raw": "tcp", "xhttp": "splithttp"}

// tcpConfigMessage is raw.Config's name before 26.12.22 (#7582). The fields are the same,
// but no core knows both names.
const tcpConfigMessage = "xray.transport.internet.tcp.Config"

func useCommonProtocolNames(stream *internet.StreamConfig) error {
	return editTransports(stream, func(stream *internet.StreamConfig) {
		if name, ok := protocolNamesEveryCoreReads[stream.ProtocolName]; ok {
			stream.ProtocolName = name
		}
		for _, transport := range stream.TransportSettings {
			if name, ok := protocolNamesEveryCoreReads[transport.ProtocolName]; ok {
				transport.ProtocolName = name
			}
		}
	})
}

func useTCPConfigMessage(stream *internet.StreamConfig) error {
	rawConfigMessage := serial.GetMessageType(&raw.Config{})
	return editTransports(stream, func(stream *internet.StreamConfig) {
		for _, transport := range stream.TransportSettings {
			if transport.Settings.GetType() == rawConfigMessage {
				transport.Settings.Type = tcpConfigMessage
			}
		}
	})
}

// editTransports applies edit to a stream and to the download stream XHTTP nests in it.
func editTransports(stream *internet.StreamConfig, edit func(*internet.StreamConfig)) error {
	if stream == nil {
		return nil
	}
	edit(stream)
	for _, transport := range stream.TransportSettings {
		if transport.Settings.GetType() != serial.GetMessageType(&splithttp.Config{}) {
			continue
		}
		message, err := transport.Settings.GetInstance()
		if err != nil {
			return err
		}
		config, ok := message.(*splithttp.Config)
		if !ok || config.DownloadSettings == nil {
			continue
		}
		if err := editTransports(config.DownloadSettings, edit); err != nil {
			return err
		}
		transport.Settings = serial.ToTypedMessage(config)
	}
	return nil
}

func inboundWithStream(inbound *core.InboundHandlerConfig, edit func(*internet.StreamConfig) error) (*core.InboundHandlerConfig, error) {
	message, err := inbound.ReceiverSettings.GetInstance()
	if err != nil {
		return nil, err
	}
	receiver, ok := message.(*proxyman.ReceiverConfig)
	if !ok {
		return nil, errors.New("the built inbound has no receiver settings")
	}
	if err := edit(receiver.StreamSettings); err != nil {
		return nil, err
	}
	return &core.InboundHandlerConfig{
		Tag: inbound.Tag, ReceiverSettings: serial.ToTypedMessage(receiver), ProxySettings: inbound.ProxySettings,
	}, nil
}

func outboundWithStream(outbound *core.OutboundHandlerConfig, edit func(*internet.StreamConfig) error) (*core.OutboundHandlerConfig, error) {
	message, err := outbound.SenderSettings.GetInstance()
	if err != nil {
		return nil, err
	}
	sender, ok := message.(*proxyman.SenderConfig)
	if !ok {
		return nil, errors.New("the built outbound has no sender settings")
	}
	if err := edit(sender.StreamSettings); err != nil {
		return nil, err
	}
	return &core.OutboundHandlerConfig{
		Tag: outbound.Tag, SenderSettings: serial.ToTypedMessage(sender), ProxySettings: outbound.ProxySettings,
		Expire: outbound.Expire, Comment: outbound.Comment,
	}, nil
}

// isUnknownTransportMessage matches the refusal of a core before 26.12.22 on raw.Config.
// It comes from parsing, before the handler exists, so the add can be sent again.
func isUnknownTransportMessage(err error) bool {
	return err != nil && strings.Contains(err.Error(), "failed to parse stream") && strings.HasSuffix(err.Error(), "not found")
}
