package runtime

import (
	"encoding/json"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func ClientTrafficToProto(c xray.ClientTraffic) *nodepb.ClientTraffic {
	return &nodepb.ClientTraffic{
		Id:           int64(c.Id),
		InboundId:    int64(c.InboundId),
		Enable:       c.Enable,
		Email:        c.Email,
		Uuid:         c.UUID,
		SubId:        c.SubId,
		Up:           c.Up,
		Down:         c.Down,
		ExpiryTime:   c.ExpiryTime,
		Total:        c.Total,
		Reset_:       int32(c.Reset),
		ResetDay:     int32(c.ResetDay),
		ResetWeekday: int32(c.ResetWeekday),
		ResetMax:     int32(c.ResetMax),
		ResetCount:   int32(c.ResetCount),
		LastOnline:   c.LastOnline,
		LastSubFetch: c.LastSubFetch,
	}
}

func ClientTrafficFromProto(pb *nodepb.ClientTraffic) xray.ClientTraffic {
	if pb == nil {
		return xray.ClientTraffic{}
	}
	return xray.ClientTraffic{
		Id:           int(pb.Id),
		InboundId:    int(pb.InboundId),
		Enable:       pb.Enable,
		Email:        pb.Email,
		UUID:         pb.Uuid,
		SubId:        pb.SubId,
		Up:           pb.Up,
		Down:         pb.Down,
		ExpiryTime:   pb.ExpiryTime,
		Total:        pb.Total,
		Reset:        int(pb.Reset_),
		ResetDay:     int(pb.ResetDay),
		ResetWeekday: int(pb.ResetWeekday),
		ResetMax:     int(pb.ResetMax),
		ResetCount:   int(pb.ResetCount),
		LastOnline:   pb.LastOnline,
		LastSubFetch: pb.LastSubFetch,
	}
}

func InboundToProto(ib *model.Inbound) *nodepb.Inbound {
	return inboundToProto(ib, true)
}

func InboundPartToProto(ib *model.Inbound) *nodepb.Inbound {
	return inboundToProto(ib, false)
}

func InboundPartFromProto(pb *nodepb.Inbound) *model.Inbound {
	return inboundFromProto(pb, false)
}

func inboundToProto(ib *model.Inbound, includeStats bool) *nodepb.Inbound {
	if ib == nil {
		return nil
	}
	out := &nodepb.Inbound{
		Id:                   int64(ib.Id),
		Up:                   ib.Up,
		Down:                 ib.Down,
		Total:                ib.Total,
		Remark:               ib.Remark,
		SubSortIndex:         int64(ib.SubSortIndex),
		ExcludeFromSub:       ib.ExcludeFromSub,
		Enable:               ib.Enable,
		ExpiryTime:           ib.ExpiryTime,
		TrafficReset:         ib.TrafficReset,
		TrafficResetDay:      int32(ib.TrafficResetDay),
		TrafficResetZone:     ib.TrafficResetZone,
		LastTrafficResetTime: ib.LastTrafficResetTime,
		Listen:               ib.Listen,
		Port:                 int32(ib.Port),
		Protocol:             string(ib.Protocol),
		Settings:             ib.Settings,
		StreamSettings:       ib.StreamSettings,
		Tag:                  ib.Tag,
		Sniffing:             ib.Sniffing,
		ShareAddrStrategy:    ib.ShareAddrStrategy,
		ShareAddr:            ib.ShareAddr,
		DisableFlow:          ib.DisableFlow,
		OriginNodeGuid:       ib.OriginNodeGuid,
	}
	if includeStats && ib.ClientStats != nil {
		out.ClientStatsPresent = true
		out.ClientStats = make([]*nodepb.ClientTraffic, len(ib.ClientStats))
		for i, cs := range ib.ClientStats {
			out.ClientStats[i] = ClientTrafficToProto(cs)
		}
	}
	if ib.PreserveClientTraffic != nil {
		v := *ib.PreserveClientTraffic
		out.PreserveClientTraffic = &v
	}
	if ib.NodeID != nil {
		v := int64(*ib.NodeID)
		out.NodeId = &v
	}
	if ib.FallbackParent != nil {
		out.FallbackParent = &nodepb.FallbackParentInfo{
			MasterId: int64(ib.FallbackParent.MasterId),
			Path:     ib.FallbackParent.Path,
		}
	}
	return out
}

func inboundFromProto(pb *nodepb.Inbound, includeStats bool) *model.Inbound {
	if pb == nil {
		return nil
	}
	out := &model.Inbound{
		Id:                   int(pb.Id),
		Up:                   pb.Up,
		Down:                 pb.Down,
		Total:                pb.Total,
		Remark:               pb.Remark,
		SubSortIndex:         int(pb.SubSortIndex),
		ExcludeFromSub:       pb.ExcludeFromSub,
		Enable:               pb.Enable,
		ExpiryTime:           pb.ExpiryTime,
		TrafficReset:         pb.TrafficReset,
		TrafficResetDay:      int(pb.TrafficResetDay),
		TrafficResetZone:     pb.TrafficResetZone,
		LastTrafficResetTime: pb.LastTrafficResetTime,
		Listen:               pb.Listen,
		Port:                 int(pb.Port),
		Protocol:             model.Protocol(pb.Protocol),
		Settings:             model.NormalizeInboundWireJSON(pb.Settings),
		StreamSettings:       model.NormalizeInboundWireJSON(pb.StreamSettings),
		Tag:                  pb.Tag,
		Sniffing:             model.NormalizeInboundWireJSON(pb.Sniffing),
		ShareAddrStrategy:    pb.ShareAddrStrategy,
		ShareAddr:            pb.ShareAddr,
		DisableFlow:          pb.DisableFlow,
		OriginNodeGuid:       pb.OriginNodeGuid,
	}
	if includeStats && (pb.ClientStatsPresent || len(pb.ClientStats) > 0) {
		out.ClientStats = make([]xray.ClientTraffic, len(pb.ClientStats))
		for i, cs := range pb.ClientStats {
			out.ClientStats[i] = ClientTrafficFromProto(cs)
		}
	}
	if pb.PreserveClientTraffic != nil {
		v := *pb.PreserveClientTraffic
		out.PreserveClientTraffic = &v
	}
	if pb.NodeId != nil {
		v := int(*pb.NodeId)
		out.NodeID = &v
	}
	if pb.FallbackParent != nil {
		out.FallbackParent = &model.FallbackParentInfo{
			MasterId: int(pb.FallbackParent.MasterId),
			Path:     pb.FallbackParent.Path,
		}
	}
	return out
}

func InboundListToProto(list []*model.Inbound) *nodepb.InboundList {
	items := make([]*nodepb.Inbound, len(list))
	for i, ib := range list {
		items[i] = InboundToProto(ib)
	}
	return &nodepb.InboundList{Items: items}
}

func InboundListFromProto(pb *nodepb.InboundList) []*model.Inbound {
	if pb == nil {
		return nil
	}
	out := make([]*model.Inbound, len(pb.Items))
	for i, ib := range pb.Items {
		out[i] = inboundFromProto(ib, true)
	}
	return out
}

// InboundConfigPushToProto mirrors wireInbound's exact normalization before dispatch.
func InboundConfigPushToProto(ib *model.Inbound, remoteNodeID int) *nodepb.InboundConfigPushRequest {
	tag := ib.Tag
	if remoteNodeID > 0 {
		tag = strings.TrimPrefix(tag, model.NodeTagPrefix(remoteNodeID))
	}
	shareAddrStrategy := strings.TrimSpace(ib.ShareAddrStrategy)
	switch shareAddrStrategy {
	case "listen", "custom":
	default:
		shareAddrStrategy = "node"
	}
	preserve := ib.PreservesClientTraffic()
	req := &nodepb.InboundConfigPushRequest{
		Total:                 ib.Total,
		Remark:                ib.Remark,
		SubSortIndex:          int64(ib.SubSortIndex),
		ExcludeFromSub:        ib.ExcludeFromSub,
		Enable:                ib.Enable,
		ExpiryTime:            ib.ExpiryTime,
		Listen:                ib.Listen,
		Port:                  int32(ib.Port),
		Protocol:              string(ib.Protocol),
		Settings:              compactConfigJSON(sanitizeSettingsForRemote(ib.Protocol, ib.Settings)),
		StreamSettings:        compactConfigJSON(sanitizeStreamSettingsForRemote(ib.StreamSettings)),
		Tag:                   tag,
		Sniffing:              compactConfigJSON(ib.Sniffing),
		ShareAddrStrategy:     shareAddrStrategy,
		ShareAddr:             ib.ShareAddr,
		DisableFlow:           ib.DisableFlow,
		TrafficResetZone:      ib.TrafficResetZone,
		PreserveClientTraffic: &preserve,
	}
	if ib.TrafficReset != "" {
		v := ib.TrafficReset
		req.TrafficReset = &v
	}
	if ib.TrafficResetDay > 0 {
		v := int32(ib.TrafficResetDay)
		req.TrafficResetDay = &v
	}
	return req
}

func InboundConfigPushFromProto(pb *nodepb.InboundConfigPushRequest, dst *model.Inbound) {
	if pb == nil || dst == nil {
		return
	}
	dst.Total = pb.Total
	dst.Remark = pb.Remark
	dst.SubSortIndex = int(pb.SubSortIndex)
	dst.ExcludeFromSub = pb.ExcludeFromSub
	dst.Enable = pb.Enable
	dst.ExpiryTime = pb.ExpiryTime
	dst.Listen = pb.Listen
	dst.Port = int(pb.Port)
	dst.Protocol = model.Protocol(pb.Protocol)
	dst.Settings = pb.Settings
	dst.StreamSettings = pb.StreamSettings
	dst.Tag = pb.Tag
	dst.Sniffing = pb.Sniffing
	dst.ShareAddrStrategy = pb.ShareAddrStrategy
	dst.ShareAddr = pb.ShareAddr
	dst.DisableFlow = pb.DisableFlow
	dst.RosterScoped = pb.RosterScoped
	dst.RemovedClients = pb.RemovedClients
	dst.RemovedStamps, dst.RemovedAgo = pb.RemovedStamps, pb.RemovedAgo
	dst.NamesChanges = pb.NamesChanges
	dst.ChangedFields = pb.ChangedFields
	dst.ChangedClients = pb.ChangedClients
	dst.JoinedClients = pb.JoinedClients
	dst.SwitchEmails, dst.SwitchStamps = pb.SwitchEmails, pb.SwitchStamps
	dst.TrafficResetZone = pb.TrafficResetZone
	if pb.TrafficReset != nil {
		dst.TrafficReset = *pb.TrafficReset
	}
	if pb.TrafficResetDay != nil {
		dst.TrafficResetDay = int(*pb.TrafficResetDay)
	}
	if pb.PreserveClientTraffic != nil {
		v := *pb.PreserveClientTraffic
		dst.PreserveClientTraffic = &v
	}
}

func RemoteInboundOptionsToProto(options []RemoteInboundOption) *nodepb.RemoteInboundOptionList {
	items := make([]*nodepb.RemoteInboundOption, len(options))
	for i, o := range options {
		items[i] = &nodepb.RemoteInboundOption{
			Id:       int64(o.Id),
			Tag:      o.Tag,
			Remark:   o.Remark,
			Listen:   o.Listen,
			Protocol: string(o.Protocol),
			Port:     int32(o.Port),

			OriginNodeGuid: o.OriginNodeGuid,
		}
	}
	return &nodepb.RemoteInboundOptionList{Items: items}
}

func RemoteInboundOptionsFromProto(pb *nodepb.RemoteInboundOptionList) []RemoteInboundOption {
	if pb == nil {
		return nil
	}
	out := make([]RemoteInboundOption, len(pb.Items))
	for i, o := range pb.Items {
		if o == nil {
			continue
		}
		out[i] = RemoteInboundOption{
			Id:       int(o.Id),
			Tag:      o.Tag,
			Remark:   o.Remark,
			Listen:   o.Listen,
			Protocol: model.Protocol(o.Protocol),
			Port:     int(o.Port),

			OriginNodeGuid: o.OriginNodeGuid,
		}
	}
	return out
}

func StringListToProto(values []string) *nodepb.StringList {
	if values == nil {
		return nil
	}
	return &nodepb.StringList{Values: values}
}

func StringListFromProto(pb *nodepb.StringList) []string {
	if pb == nil {
		return nil
	}
	if len(pb.Values) == 0 {
		return []string{}
	}
	return append([]string(nil), pb.Values...)
}

func StringListMapToProto(m map[string][]string) *nodepb.StringListMap {
	if m == nil {
		return nil
	}
	entries := make(map[string]*nodepb.StringList, len(m))
	for k, vals := range m {
		entries[k] = &nodepb.StringList{Values: vals}
	}
	return &nodepb.StringListMap{Entries: entries}
}

func StringListMapFromProto(pb *nodepb.StringListMap) map[string][]string {
	if pb == nil {
		return nil
	}
	out := make(map[string][]string, len(pb.Entries))
	for k, list := range pb.Entries {
		if list == nil || len(list.Values) == 0 {
			out[k] = []string{}
		} else {
			out[k] = append([]string(nil), list.Values...)
		}
	}
	return out
}

func LastOnlineMapToProto(m map[string]int64) *nodepb.LastOnlineMap {
	if m == nil {
		return nil
	}
	entries := make(map[string]int64, len(m))
	for k, v := range m {
		entries[k] = v
	}
	return &nodepb.LastOnlineMap{Entries: entries}
}

func LastOnlineMapFromProto(pb *nodepb.LastOnlineMap) map[string]int64 {
	if pb == nil {
		return nil
	}
	out := make(map[string]int64, len(pb.Entries))
	for k, v := range pb.Entries {
		out[k] = v
	}
	return out
}

func TrafficSnapshotToProto(s *NodeTrafficSnapshotV1) *nodepb.NodeTrafficSnapshotV1 {
	if s == nil {
		return nil
	}
	out := &nodepb.NodeTrafficSnapshotV1{
		Version:           int32(s.Version),
		Revision:          s.Revision,
		StructureRevision: s.StructureRevision,
		OnlineEmails:      StringListToProto(s.OnlineEmails),
		OnlineTree:        StringListMapToProto(s.OnlineTree),
		ActiveInboundTree: StringListMapToProto(s.ActiveInboundTree),
		LastOnlineMap:     LastOnlineMapToProto(s.LastOnlineMap),
		ConfigSequence:    s.ConfigSequence,
		ConfigRun:         s.ConfigRun,
	}
	if s.Structure != nil {
		st := &nodepb.NodeSnapshotStructure{}
		if s.Structure.Inbounds != nil {
			st.InboundsPresent = true
			st.Inbounds = make([]*nodepb.Inbound, len(s.Structure.Inbounds))
			for i, ib := range s.Structure.Inbounds {
				st.Inbounds[i] = inboundToProto(ib, false)
			}
		}
		if s.Structure.InboundRefs != nil {
			st.InboundRefsPresent = true
			backing := make([]nodepb.NodeSnapshotInboundRef, len(s.Structure.InboundRefs))
			st.InboundRefs = make([]*nodepb.NodeSnapshotInboundRef, len(s.Structure.InboundRefs))
			for i, ref := range s.Structure.InboundRefs {
				backing[i] = nodepb.NodeSnapshotInboundRef{
					Id:    int64(ref.ID),
					Token: ref.Token,
				}
				st.InboundRefs[i] = &backing[i]
			}
		}
		if s.Structure.Attachments != nil {
			st.AttachmentsPresent = true
			backing := make([]nodepb.NodeSnapshotAttachment, len(s.Structure.Attachments))
			st.Attachments = make([]*nodepb.NodeSnapshotAttachment, len(s.Structure.Attachments))
			for i, a := range s.Structure.Attachments {
				backing[i] = nodepb.NodeSnapshotAttachment{
					InboundId: int64(a.InboundID),
					Email:     a.Email,
				}
				st.Attachments[i] = &backing[i]
			}
		}
		out.Structure = st
	}
	if s.InboundTraffic != nil {
		out.InboundTrafficPresent = true
		backing := make([]nodepb.NodeInboundTraffic, len(s.InboundTraffic))
		out.InboundTraffic = make([]*nodepb.NodeInboundTraffic, len(s.InboundTraffic))
		for i, row := range s.InboundTraffic {
			backing[i] = nodepb.NodeInboundTraffic{
				Id:           int64(row.ID),
				Up:           row.Up,
				Down:         row.Down,
				CounterEpoch: row.CounterEpoch,
			}
			out.InboundTraffic[i] = &backing[i]
		}
	}
	if s.Clients != nil {
		out.ClientsPresent = true
		backing := make([]nodepb.NodeClientTraffic, len(s.Clients))
		out.Clients = make([]*nodepb.NodeClientTraffic, len(s.Clients))
		for i, c := range s.Clients {
			backing[i] = nodepb.NodeClientTraffic{
				Id:           int64(c.ID),
				InboundId:    int64(c.InboundID),
				Email:        c.Email,
				Enable:       c.Enable,
				Up:           c.Up,
				Down:         c.Down,
				Total:        c.Total,
				ExpiryTime:   c.ExpiryTime,
				Reset_:       int32(c.Reset),
				ResetDay:     int32(c.ResetDay),
				ResetWeekday: int32(c.ResetWeekday),
				ResetMax:     int32(c.ResetMax),
				ResetCount:   int32(c.ResetCount),
				CounterEpoch: c.CounterEpoch,
				LastOnline:   c.LastOnline,
				SwitchedAt:   c.SwitchedAt,
				SwitchedOff:  c.SwitchedOff,
			}
			out.Clients[i] = &backing[i]
		}
	}
	return out
}

func TrafficSnapshotFromProto(pb *nodepb.NodeTrafficSnapshotV1) NodeTrafficSnapshotV1 {
	var out NodeTrafficSnapshotV1
	if pb == nil {
		return out
	}
	out.Version = int(pb.Version)
	out.Revision = pb.Revision
	out.StructureRevision = pb.StructureRevision
	out.OnlineEmails = StringListFromProto(pb.OnlineEmails)
	out.OnlineTree = StringListMapFromProto(pb.OnlineTree)
	out.ActiveInboundTree = StringListMapFromProto(pb.ActiveInboundTree)
	out.LastOnlineMap = LastOnlineMapFromProto(pb.LastOnlineMap)
	out.ConfigSequence, out.ConfigRun = pb.ConfigSequence, pb.ConfigRun
	if pb.Structure != nil {
		st := &NodeSnapshotStructure{}
		if pb.Structure.InboundsPresent || len(pb.Structure.Inbounds) > 0 {
			st.Inbounds = make([]*model.Inbound, len(pb.Structure.Inbounds))
			for i, ib := range pb.Structure.Inbounds {
				st.Inbounds[i] = inboundFromProto(ib, false)
			}
		}
		if pb.Structure.InboundRefsPresent || len(pb.Structure.InboundRefs) > 0 {
			st.InboundRefs = make([]NodeSnapshotInboundRef, len(pb.Structure.InboundRefs))
			for i, ref := range pb.Structure.InboundRefs {
				if ref != nil {
					st.InboundRefs[i] = NodeSnapshotInboundRef{
						ID:    int(ref.Id),
						Token: ref.Token,
					}
				}
			}
		}
		if pb.Structure.AttachmentsPresent || len(pb.Structure.Attachments) > 0 {
			st.Attachments = make([]NodeSnapshotAttachment, len(pb.Structure.Attachments))
			for i, a := range pb.Structure.Attachments {
				if a != nil {
					st.Attachments[i] = NodeSnapshotAttachment{
						InboundID: int(a.InboundId),
						Email:     a.Email,
					}
				}
			}
		}
		out.Structure = st
	}
	if pb.InboundTrafficPresent || len(pb.InboundTraffic) > 0 {
		out.InboundTraffic = make([]NodeInboundTraffic, len(pb.InboundTraffic))
		for i, row := range pb.InboundTraffic {
			if row != nil {
				out.InboundTraffic[i] = NodeInboundTraffic{
					ID:           int(row.Id),
					Up:           row.Up,
					Down:         row.Down,
					CounterEpoch: row.CounterEpoch,
				}
			}
		}
	}
	if pb.ClientsPresent || len(pb.Clients) > 0 {
		out.Clients = make([]NodeClientTraffic, len(pb.Clients))
		for i, c := range pb.Clients {
			if c != nil {
				out.Clients[i] = NodeClientTraffic{
					ID:           int(c.Id),
					InboundID:    int(c.InboundId),
					Email:        c.Email,
					Enable:       c.Enable,
					Up:           c.Up,
					Down:         c.Down,
					Total:        c.Total,
					ExpiryTime:   c.ExpiryTime,
					Reset:        int(c.Reset_),
					ResetDay:     int(c.ResetDay),
					ResetWeekday: int(c.ResetWeekday),
					ResetMax:     int(c.ResetMax),
					ResetCount:   int(c.ResetCount),
					CounterEpoch: c.CounterEpoch,
					LastOnline:   c.LastOnline,
					SwitchedAt:   c.SwitchedAt,
					SwitchedOff:  c.SwitchedOff,
				}
			}
		}
	}
	return out
}

func ptrStr(v string) *string { return &v }
func ptrInt32(v int) *int32   { x := int32(v); return &x }
func ptrInt64(v int64) *int64 { return &v }
func ptrBool(v bool) *bool    { return &v }

// ClientToProto matches json.Marshal(model.Client) field presence (non-omitempty
// fields always present, omitempty fields set only when non-zero/non-nil).
func ClientToProto(c model.Client) *nodepb.Client {
	out := &nodepb.Client{
		Security:     ptrStr(c.Security),
		Email:        ptrStr(c.Email),
		LimitIp:      ptrInt32(c.LimitIP),
		TotalGb:      ptrInt64(c.TotalGB),
		ExpiryTime:   ptrInt64(c.ExpiryTime),
		Enable:       ptrBool(c.Enable),
		TgId:         ptrInt64(c.TgID),
		SubId:        ptrStr(c.SubID),
		Comment:      ptrStr(c.Comment),
		Reset_:       ptrInt32(c.Reset),
		ResetDay:     ptrInt32(c.ResetDay),
		ResetWeekday: ptrInt32(c.ResetWeekday),
		ResetMax:     ptrInt32(c.ResetMax),
	}
	if c.ID != "" {
		out.Id = ptrStr(c.ID)
	}
	if c.Password != "" {
		out.Password = ptrStr(c.Password)
	}
	if c.Flow != "" {
		out.Flow = ptrStr(c.Flow)
	}
	if c.Reverse != nil {
		out.Reverse = &nodepb.ClientReverse{Tag: c.Reverse.Tag}
	}
	if c.Auth != "" {
		out.Auth = ptrStr(c.Auth)
	}
	if len(c.WireguardDevices) > 0 {
		items := make([]*nodepb.WireguardDevice, len(c.WireguardDevices))
		for i, d := range c.WireguardDevices {
			items[i] = &nodepb.WireguardDevice{
				Id:                d.Id,
				Name:              d.Name,
				Enable:            d.Enable,
				PrivateKey:        d.PrivateKey,
				PublicKey:         d.PublicKey,
				PreSharedKey:      d.PreSharedKey,
				AllowedIps:        append([]string(nil), d.AllowedIPs...),
				AllowedIpsPresent: d.AllowedIPs != nil,
			}
		}
		out.WireguardDevices = &nodepb.WireguardDeviceList{Items: items}
	}
	if c.WgDeviceLimit != 0 {
		out.WgDeviceLimit = ptrInt32(c.WgDeviceLimit)
	}
	if c.PrivateKey != "" {
		out.PrivateKey = ptrStr(c.PrivateKey)
	}
	if c.PublicKey != "" {
		out.PublicKey = ptrStr(c.PublicKey)
	}
	if len(c.AllowedIPs) > 0 {
		out.AllowedIps = &nodepb.StringList{Values: append([]string(nil), c.AllowedIPs...)}
	}
	if len(c.ClientHostRuleIds) > 0 {
		vals := make([]int64, len(c.ClientHostRuleIds))
		for i, id := range c.ClientHostRuleIds {
			vals[i] = int64(id)
		}
		out.ClientHostRuleIds = &nodepb.Int64List{Values: vals}
	}
	if len(c.AllowedIPsByInbound) > 0 {
		entries := make(map[int64]*nodepb.StringList, len(c.AllowedIPsByInbound))
		for k, vals := range c.AllowedIPsByInbound {
			entries[int64(k)] = &nodepb.StringList{Values: append([]string(nil), vals...)}
		}
		out.AllowedIpsByInbound = &nodepb.AllowedIPsByInboundMap{Entries: entries}
	}
	if c.PreSharedKey != "" {
		out.PreSharedKey = ptrStr(c.PreSharedKey)
	}
	if c.KeepAlive != nil {
		v := string(*c.KeepAlive)
		out.KeepAlive = &v
	}
	if c.ForwardedPorts != nil {
		v := *c.ForwardedPorts
		out.ForwardedPorts = &v
	}
	if c.Secret != "" {
		out.Secret = ptrStr(c.Secret)
	}
	if c.AdTag != "" {
		out.AdTag = ptrStr(c.AdTag)
	}
	if c.Group != "" {
		out.Group = ptrStr(c.Group)
	}
	if c.TrafficReset != "" {
		out.TrafficReset = ptrStr(c.TrafficReset)
	}
	if c.TrafficResetDay != 0 {
		out.TrafficResetDay = ptrInt32(c.TrafficResetDay)
	}
	if c.CreatedAt != 0 {
		out.CreatedAt = ptrInt64(c.CreatedAt)
	}
	if c.UpdatedAt != 0 {
		out.UpdatedAt = ptrInt64(c.UpdatedAt)
	}
	return out
}

func hasJSONKey(keys map[string]json.RawMessage, name string) (json.RawMessage, bool) {
	for k, v := range keys {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

// ClientJSONToProto parses a raw client JSON payload into a typed Protobuf Client,
// populating only the fields explicitly present in raw (including explicit zero/null/empty).
func ClientJSONToProto(raw json.RawMessage) (*nodepb.Client, error) {
	var withHwid struct {
		model.Client
		LimitHwid int `json:"limitHwid"`
	}
	if err := json.Unmarshal(raw, &withHwid); err != nil {
		return nil, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, err
	}
	c := withHwid.Client
	out := &nodepb.Client{}
	if _, ok := hasJSONKey(keys, "id"); ok {
		out.Id = ptrStr(c.ID)
	}
	if _, ok := hasJSONKey(keys, "security"); ok {
		out.Security = ptrStr(c.Security)
	}
	if _, ok := hasJSONKey(keys, "password"); ok {
		out.Password = ptrStr(c.Password)
	}
	if _, ok := hasJSONKey(keys, "flow"); ok {
		out.Flow = ptrStr(c.Flow)
	}
	if _, ok := hasJSONKey(keys, "reverse"); ok {
		if c.Reverse != nil {
			out.Reverse = &nodepb.ClientReverse{Tag: c.Reverse.Tag}
		} else {
			out.ReverseExplicitNull = true
		}
	}
	if _, ok := hasJSONKey(keys, "auth"); ok {
		out.Auth = ptrStr(c.Auth)
	}
	if _, ok := hasJSONKey(keys, "wireguardDevices"); ok {
		items := make([]*nodepb.WireguardDevice, len(c.WireguardDevices))
		for i, d := range c.WireguardDevices {
			items[i] = &nodepb.WireguardDevice{
				Id:                d.Id,
				Name:              d.Name,
				Enable:            d.Enable,
				PrivateKey:        d.PrivateKey,
				PublicKey:         d.PublicKey,
				PreSharedKey:      d.PreSharedKey,
				AllowedIps:        append([]string(nil), d.AllowedIPs...),
				AllowedIpsPresent: d.AllowedIPs != nil,
			}
		}
		out.WireguardDevices = &nodepb.WireguardDeviceList{Items: items}
	}
	if _, ok := hasJSONKey(keys, "wgDeviceLimit"); ok {
		out.WgDeviceLimit = ptrInt32(c.WgDeviceLimit)
	}
	if _, ok := hasJSONKey(keys, "privateKey"); ok {
		out.PrivateKey = ptrStr(c.PrivateKey)
	}
	if _, ok := hasJSONKey(keys, "publicKey"); ok {
		out.PublicKey = ptrStr(c.PublicKey)
	}
	if _, ok := hasJSONKey(keys, "allowedIPs"); ok {
		out.AllowedIps = &nodepb.StringList{Values: append([]string(nil), c.AllowedIPs...)}
	}
	if _, ok := hasJSONKey(keys, "clientHostRuleIds"); ok {
		vals := make([]int64, len(c.ClientHostRuleIds))
		for i, id := range c.ClientHostRuleIds {
			vals[i] = int64(id)
		}
		out.ClientHostRuleIds = &nodepb.Int64List{Values: vals}
	}
	if _, ok := hasJSONKey(keys, "allowedIPsByInbound"); ok {
		entries := make(map[int64]*nodepb.StringList, len(c.AllowedIPsByInbound))
		for k, vals := range c.AllowedIPsByInbound {
			entries[int64(k)] = &nodepb.StringList{Values: append([]string(nil), vals...)}
		}
		out.AllowedIpsByInbound = &nodepb.AllowedIPsByInboundMap{Entries: entries}
	}
	if _, ok := hasJSONKey(keys, "preSharedKey"); ok {
		out.PreSharedKey = ptrStr(c.PreSharedKey)
	}
	if _, ok := hasJSONKey(keys, "keepAlive"); ok && c.KeepAlive != nil {
		v := string(*c.KeepAlive)
		out.KeepAlive = &v
	}
	if _, ok := hasJSONKey(keys, "forwardedPorts"); ok && c.ForwardedPorts != nil {
		v := *c.ForwardedPorts
		out.ForwardedPorts = &v
	}
	if _, ok := hasJSONKey(keys, "secret"); ok {
		out.Secret = ptrStr(c.Secret)
	}
	if _, ok := hasJSONKey(keys, "adTag"); ok {
		out.AdTag = ptrStr(c.AdTag)
	}
	if _, ok := hasJSONKey(keys, "email"); ok {
		out.Email = ptrStr(c.Email)
	}
	if _, ok := hasJSONKey(keys, "limitIp"); ok {
		out.LimitIp = ptrInt32(c.LimitIP)
	}
	if _, ok := hasJSONKey(keys, "totalGB"); ok {
		out.TotalGb = ptrInt64(c.TotalGB)
	}
	if _, ok := hasJSONKey(keys, "expiryTime"); ok {
		out.ExpiryTime = ptrInt64(c.ExpiryTime)
	}
	if _, ok := hasJSONKey(keys, "enable"); ok {
		out.Enable = ptrBool(c.Enable)
	}
	if _, ok := hasJSONKey(keys, "tgId"); ok {
		out.TgId = ptrInt64(c.TgID)
	}
	if _, ok := hasJSONKey(keys, "subId"); ok {
		out.SubId = ptrStr(c.SubID)
	}
	if _, ok := hasJSONKey(keys, "group"); ok {
		out.Group = ptrStr(c.Group)
	}
	if _, ok := hasJSONKey(keys, "comment"); ok {
		out.Comment = ptrStr(c.Comment)
	}
	if _, ok := hasJSONKey(keys, "reset"); ok {
		out.Reset_ = ptrInt32(c.Reset)
	}
	if _, ok := hasJSONKey(keys, "resetDay"); ok {
		out.ResetDay = ptrInt32(c.ResetDay)
	}
	if _, ok := hasJSONKey(keys, "resetWeekday"); ok {
		out.ResetWeekday = ptrInt32(c.ResetWeekday)
	}
	if _, ok := hasJSONKey(keys, "resetMax"); ok {
		out.ResetMax = ptrInt32(c.ResetMax)
	}
	if _, ok := hasJSONKey(keys, "trafficReset"); ok {
		out.TrafficReset = ptrStr(c.TrafficReset)
	}
	if _, ok := hasJSONKey(keys, "trafficResetDay"); ok {
		out.TrafficResetDay = ptrInt32(c.TrafficResetDay)
	}
	if _, ok := hasJSONKey(keys, "created_at"); ok {
		out.CreatedAt = ptrInt64(c.CreatedAt)
	}
	if _, ok := hasJSONKey(keys, "updated_at"); ok {
		out.UpdatedAt = ptrInt64(c.UpdatedAt)
	}
	if _, ok := hasJSONKey(keys, "limitHwid"); ok {
		out.LimitHwid = ptrInt32(withHwid.LimitHwid)
	}
	return out, nil
}

// ClientFromProto converts a typed Protobuf Client back to model.Client,
// optional limitHwid, and the exact list of present field names for partial updates.
func ClientFromProto(pb *nodepb.Client) (model.Client, int, []string) {
	var c model.Client
	var limitHwid int
	if pb == nil {
		return c, 0, nil
	}
	present := make([]string, 0, 24)
	if pb.Id != nil {
		c.ID = *pb.Id
		present = append(present, "id")
	}
	if pb.Security != nil {
		c.Security = *pb.Security
		present = append(present, "security")
	}
	if pb.Password != nil {
		c.Password = *pb.Password
		present = append(present, "password")
	}
	if pb.Flow != nil {
		c.Flow = *pb.Flow
		present = append(present, "flow")
	}
	if pb.Reverse != nil {
		c.Reverse = &model.ClientReverse{Tag: pb.Reverse.Tag}
		present = append(present, "reverse")
	} else if pb.ReverseExplicitNull {
		present = append(present, "reverse")
	}
	if pb.Auth != nil {
		c.Auth = *pb.Auth
		present = append(present, "auth")
	}
	if pb.WireguardDevices != nil {
		present = append(present, "wireguardDevices")
		c.WireguardDevices = make([]model.WireguardDevice, len(pb.WireguardDevices.Items))
		for i, d := range pb.WireguardDevices.Items {
			if d == nil {
				continue
			}
			var allowed []string
			if d.AllowedIpsPresent || len(d.AllowedIps) > 0 {
				allowed = make([]string, len(d.AllowedIps))
				copy(allowed, d.AllowedIps)
			}
			c.WireguardDevices[i] = model.WireguardDevice{
				Id:           d.Id,
				Name:         d.Name,
				Enable:       d.Enable,
				PrivateKey:   d.PrivateKey,
				PublicKey:    d.PublicKey,
				PreSharedKey: d.PreSharedKey,
				AllowedIPs:   allowed,
			}
		}
	}
	if pb.WgDeviceLimit != nil {
		c.WgDeviceLimit = int(*pb.WgDeviceLimit)
		present = append(present, "wgDeviceLimit")
	}
	if pb.PrivateKey != nil {
		c.PrivateKey = *pb.PrivateKey
		present = append(present, "privateKey")
	}
	if pb.PublicKey != nil {
		c.PublicKey = *pb.PublicKey
		present = append(present, "publicKey")
	}
	if pb.AllowedIps != nil {
		present = append(present, "allowedIPs")
		c.AllowedIPs = make([]string, len(pb.AllowedIps.Values))
		copy(c.AllowedIPs, pb.AllowedIps.Values)
	}
	if pb.ClientHostRuleIds != nil {
		present = append(present, "clientHostRuleIds")
		c.ClientHostRuleIds = make([]int, len(pb.ClientHostRuleIds.Values))
		for i, id := range pb.ClientHostRuleIds.Values {
			c.ClientHostRuleIds[i] = int(id)
		}
	}
	if pb.AllowedIpsByInbound != nil {
		present = append(present, "allowedIPsByInbound")
		c.AllowedIPsByInbound = make(map[int][]string, len(pb.AllowedIpsByInbound.Entries))
		for k, vals := range pb.AllowedIpsByInbound.Entries {
			if vals == nil || len(vals.Values) == 0 {
				c.AllowedIPsByInbound[int(k)] = []string{}
			} else {
				c.AllowedIPsByInbound[int(k)] = append([]string(nil), vals.Values...)
			}
		}
	}
	if pb.PreSharedKey != nil {
		c.PreSharedKey = *pb.PreSharedKey
		present = append(present, "preSharedKey")
	}
	if pb.KeepAlive != nil {
		v := model.KeepAliveValue(*pb.KeepAlive)
		c.KeepAlive = &v
		present = append(present, "keepAlive")
	}
	if pb.ForwardedPorts != nil {
		v := *pb.ForwardedPorts
		c.ForwardedPorts = &v
		present = append(present, "forwardedPorts")
	}
	if pb.Secret != nil {
		c.Secret = *pb.Secret
		present = append(present, "secret")
	}
	if pb.AdTag != nil {
		c.AdTag = *pb.AdTag
		present = append(present, "adTag")
	}
	if pb.Email != nil {
		c.Email = *pb.Email
		present = append(present, "email")
	}
	if pb.LimitIp != nil {
		c.LimitIP = int(*pb.LimitIp)
		present = append(present, "limitIp")
	}
	if pb.TotalGb != nil {
		c.TotalGB = *pb.TotalGb
		present = append(present, "totalGB")
	}
	if pb.ExpiryTime != nil {
		c.ExpiryTime = *pb.ExpiryTime
		present = append(present, "expiryTime")
	}
	if pb.Enable != nil {
		c.Enable = *pb.Enable
		present = append(present, "enable")
	}
	if pb.TgId != nil {
		c.TgID = *pb.TgId
		present = append(present, "tgId")
	}
	if pb.SubId != nil {
		c.SubID = *pb.SubId
		present = append(present, "subId")
	}
	if pb.Group != nil {
		c.Group = *pb.Group
		present = append(present, "group")
	}
	if pb.Comment != nil {
		c.Comment = *pb.Comment
		present = append(present, "comment")
	}
	if pb.Reset_ != nil {
		c.Reset = int(*pb.Reset_)
		present = append(present, "reset")
	}
	if pb.ResetDay != nil {
		c.ResetDay = int(*pb.ResetDay)
		present = append(present, "resetDay")
	}
	if pb.ResetWeekday != nil {
		c.ResetWeekday = int(*pb.ResetWeekday)
		present = append(present, "resetWeekday")
	}
	if pb.ResetMax != nil {
		c.ResetMax = int(*pb.ResetMax)
		present = append(present, "resetMax")
	}
	if pb.TrafficReset != nil {
		c.TrafficReset = *pb.TrafficReset
		present = append(present, "trafficReset")
	}
	if pb.TrafficResetDay != nil {
		c.TrafficResetDay = int(*pb.TrafficResetDay)
		present = append(present, "trafficResetDay")
	}
	if pb.CreatedAt != nil {
		c.CreatedAt = *pb.CreatedAt
		present = append(present, "created_at")
	}
	if pb.UpdatedAt != nil {
		c.UpdatedAt = *pb.UpdatedAt
		present = append(present, "updated_at")
	}
	if pb.LimitHwid != nil {
		limitHwid = int(*pb.LimitHwid)
		present = append(present, "limitHwid")
	}
	return c, limitHwid, present
}

func InboundClientIPsToProto(rows []model.InboundClientIps) *nodepb.InboundClientIpsList {
	items := make([]*nodepb.InboundClientIps, len(rows))
	for i, row := range rows {
		items[i] = &nodepb.InboundClientIps{
			Id:          int64(row.Id),
			ClientEmail: row.ClientEmail,
			Ips:         row.Ips,
		}
	}
	return &nodepb.InboundClientIpsList{Items: items}
}

func InboundClientIPsFromProto(pb *nodepb.InboundClientIpsList) []model.InboundClientIps {
	if pb == nil {
		return nil
	}
	out := make([]model.InboundClientIps, len(pb.Items))
	for i, row := range pb.Items {
		if row == nil {
			continue
		}
		out[i] = model.InboundClientIps{
			Id:          int(row.Id),
			ClientEmail: row.ClientEmail,
			Ips:         row.Ips,
		}
	}
	return out
}

func ClientIPsByGuidToProto(data map[string]map[string][]model.ClientIpEntry) *nodepb.ClientIpsByGuidMap {
	if data == nil {
		return nil
	}
	byGuid := make(map[string]*nodepb.EmailClientIpsMap, len(data))
	for guid, emails := range data {
		byEmail := make(map[string]*nodepb.ClientIpEntryList, len(emails))
		for email, entries := range emails {
			pbEntries := make([]*nodepb.ClientIpEntry, len(entries))
			for i, e := range entries {
				pbEntries[i] = &nodepb.ClientIpEntry{Ip: e.IP, Timestamp: e.Timestamp}
			}
			byEmail[email] = &nodepb.ClientIpEntryList{Entries: pbEntries}
		}
		byGuid[guid] = &nodepb.EmailClientIpsMap{ByEmail: byEmail}
	}
	return &nodepb.ClientIpsByGuidMap{ByGuid: byGuid}
}

func ClientIPsByGuidFromProto(pb *nodepb.ClientIpsByGuidMap) map[string]map[string][]model.ClientIpEntry {
	out := map[string]map[string][]model.ClientIpEntry{}
	if pb == nil {
		return out
	}
	for guid, emailMap := range pb.ByGuid {
		byEmail := make(map[string][]model.ClientIpEntry)
		if emailMap != nil {
			for email, list := range emailMap.ByEmail {
				if list == nil || len(list.Entries) == 0 {
					byEmail[email] = []model.ClientIpEntry{}
					continue
				}
				entries := make([]model.ClientIpEntry, len(list.Entries))
				for i, e := range list.Entries {
					if e != nil {
						entries[i] = model.ClientIpEntry{IP: e.Ip, Timestamp: e.Timestamp}
					}
				}
				byEmail[email] = entries
			}
		}
		out[guid] = byEmail
	}
	return out
}

func NodeTelemetryToProto(t *model.NodeTelemetry) *nodepb.NodeTelemetry {
	if t == nil {
		return nil
	}
	out := &nodepb.NodeTelemetry{
		SampledAt:     t.SampledAt,
		ResourceScope: t.ResourceScope,
	}
	if t.SampleAgeMillis != nil {
		v := *t.SampleAgeMillis
		out.SampleAgeMillis = &v
	}
	if t.CpuPct != nil {
		v := *t.CpuPct
		out.CpuPct = &v
	}
	if t.PhysicalCores != nil {
		v := int32(*t.PhysicalCores)
		out.PhysicalCores = &v
	}
	if t.LogicalCores != nil {
		v := int32(*t.LogicalCores)
		out.LogicalCores = &v
	}
	if t.MemUsedBytes != nil {
		v := *t.MemUsedBytes
		out.MemUsedBytes = &v
	}
	if t.MemTotalBytes != nil {
		v := *t.MemTotalBytes
		out.MemTotalBytes = &v
	}
	if t.MemAvailableBytes != nil {
		v := *t.MemAvailableBytes
		out.MemAvailableBytes = &v
	}
	if t.TCPCount != nil {
		v := int32(*t.TCPCount)
		out.TcpCount = &v
	}
	if t.UDPCount != nil {
		v := int32(*t.UDPCount)
		out.UdpCount = &v
	}
	if t.Load1 != nil {
		v := *t.Load1
		out.Load1 = &v
	}
	if t.Load5 != nil {
		v := *t.Load5
		out.Load5 = &v
	}
	if t.Load15 != nil {
		v := *t.Load15
		out.Load15 = &v
	}
	if t.UptimeSecs != nil {
		v := *t.UptimeSecs
		out.UptimeSecs = &v
	}
	if t.NetUp != nil {
		v := *t.NetUp
		out.NetUp = &v
	}
	if t.NetDown != nil {
		v := *t.NetDown
		out.NetDown = &v
	}
	return out
}

func NodeTelemetryFromProto(pb *nodepb.NodeTelemetry) *model.NodeTelemetry {
	if pb == nil {
		return nil
	}
	out := &model.NodeTelemetry{
		SampledAt:     pb.SampledAt,
		ResourceScope: pb.ResourceScope,
	}
	if pb.SampleAgeMillis != nil {
		v := *pb.SampleAgeMillis
		out.SampleAgeMillis = &v
	}
	if pb.CpuPct != nil {
		v := *pb.CpuPct
		out.CpuPct = &v
	}
	if pb.PhysicalCores != nil {
		v := int(*pb.PhysicalCores)
		out.PhysicalCores = &v
	}
	if pb.LogicalCores != nil {
		v := int(*pb.LogicalCores)
		out.LogicalCores = &v
	}
	if pb.MemUsedBytes != nil {
		v := *pb.MemUsedBytes
		out.MemUsedBytes = &v
	}
	if pb.MemTotalBytes != nil {
		v := *pb.MemTotalBytes
		out.MemTotalBytes = &v
	}
	if pb.MemAvailableBytes != nil {
		v := *pb.MemAvailableBytes
		out.MemAvailableBytes = &v
	}
	if pb.TcpCount != nil {
		v := int(*pb.TcpCount)
		out.TCPCount = &v
	}
	if pb.UdpCount != nil {
		v := int(*pb.UdpCount)
		out.UDPCount = &v
	}
	if pb.Load1 != nil {
		v := *pb.Load1
		out.Load1 = &v
	}
	if pb.Load5 != nil {
		v := *pb.Load5
		out.Load5 = &v
	}
	if pb.Load15 != nil {
		v := *pb.Load15
		out.Load15 = &v
	}
	if pb.UptimeSecs != nil {
		v := *pb.UptimeSecs
		out.UptimeSecs = &v
	}
	if pb.NetUp != nil {
		v := *pb.NetUp
		out.NetUp = &v
	}
	if pb.NetDown != nil {
		v := *pb.NetDown
		out.NetDown = &v
	}
	return out
}

func NodeSummaryListToProto(list []model.NodeSummary) *nodepb.NodeSummaryList {
	items := make([]*nodepb.NodeSummary, len(list))
	for i, n := range list {
		item := &nodepb.NodeSummary{
			Guid:          n.Guid,
			ParentGuid:    n.ParentGuid,
			Name:          n.Name,
			Address:       n.Address,
			Scheme:        n.Scheme,
			Port:          int32(n.Port),
			Status:        n.Status,
			LastHeartbeat: n.LastHeartbeat,
			LatencyMs:     int32(n.LatencyMs),
			PanelVersion:  n.PanelVersion,
			XrayVersion:   n.XrayVersion,
			XrayState:     n.XrayState,
			XrayError:     n.XrayError,
			BasePath:      n.BasePath,
			Telemetry:     NodeTelemetryToProto(n.Telemetry),
			Instance:      n.Instance,
			Key:           n.Key,
		}
		for _, server := range n.Below {
			item.Below = append(item.Below, &nodepb.ServerRef{Guid: server.Guid, Instance: server.Instance})
		}
		if n.Enabled != nil {
			v := *n.Enabled
			item.Enabled = &v
		}
		items[i] = item
	}
	return &nodepb.NodeSummaryList{Items: items}
}

func NodeSummaryListFromProto(pb *nodepb.NodeSummaryList) []model.NodeSummary {
	if pb == nil {
		return nil
	}
	out := make([]model.NodeSummary, len(pb.Items))
	for i, n := range pb.Items {
		if n == nil {
			continue
		}
		item := model.NodeSummary{
			Guid:          n.Guid,
			ParentGuid:    n.ParentGuid,
			Name:          n.Name,
			Address:       n.Address,
			Scheme:        n.Scheme,
			Port:          int(n.Port),
			Status:        n.Status,
			LastHeartbeat: n.LastHeartbeat,
			LatencyMs:     int(n.LatencyMs),
			PanelVersion:  n.PanelVersion,
			XrayVersion:   n.XrayVersion,
			XrayState:     n.XrayState,
			XrayError:     n.XrayError,
			BasePath:      n.BasePath,
			Telemetry:     NodeTelemetryFromProto(n.Telemetry),
			Instance:      n.Instance,
			Key:           n.Key,
		}
		for _, server := range n.Below {
			item.Below = append(item.Below, model.ServerRef{Guid: server.GetGuid(), Instance: server.GetInstance()})
		}
		if n.Enabled != nil {
			v := *n.Enabled
			item.Enabled = &v
		}
		out[i] = item
	}
	return out
}

func HostGroupListToProto(groups []*entity.HostGroup) *nodepb.HostGroupList {
	items := make([]*nodepb.HostGroup, len(groups))
	for i, g := range groups {
		if g == nil {
			continue
		}
		ids := make([]int64, len(g.InboundIds))
		for j, id := range g.InboundIds {
			ids[j] = int64(id)
		}
		items[i] = &nodepb.HostGroup{
			GroupId:                g.GroupId,
			InboundIds:             ids,
			Hosts:                  append([]string(nil), g.Hosts...),
			SortOrder:              int32(g.SortOrder),
			Remark:                 g.Remark,
			ServerDescription:      g.ServerDescription,
			IsDisabled:             g.IsDisabled,
			IsHidden:               g.IsHidden,
			Tags:                   append([]string(nil), g.Tags...),
			Port:                   int32(g.Port),
			Security:               g.Security,
			Sni:                    g.Sni,
			Snis:                   append([]string(nil), g.Snis...),
			SniSharedRandom:        g.SniSharedRandom,
			HostHeader:             g.HostHeader,
			Path:                   g.Path,
			Alpn:                   append([]string(nil), g.Alpn...),
			Fingerprint:            g.Fingerprint,
			CipherSuites:           g.CipherSuites,
			OverrideSniFromAddress: g.OverrideSniFromAddress,
			KeepSniBlank:           g.KeepSniBlank,
			PinnedPeerCertSha256:   append([]string(nil), g.PinnedPeerCertSha256...),
			VerifyPeerCertByName:   g.VerifyPeerCertByName,
			AllowInsecure:          g.AllowInsecure,
			EchConfigList:          g.EchConfigList,
			MuxParams:              g.MuxParams,
			SockoptParams:          g.SockoptParams,
			FinalMask:              g.FinalMask,
			VlessRoute:             g.VlessRoute,
			ExcludeFromSubTypes:    append([]string(nil), g.ExcludeFromSubTypes...),
			NodeGuids:              append([]string(nil), g.NodeGuids...),
			MihomoIpVersion:        g.MihomoIpVersion,
			MihomoX25519:           g.MihomoX25519,
			ShuffleHost:            g.ShuffleHost,
			RandomCount:            int32(g.RandomCount),
		}
		for _, row := range g.Rows {
			items[i].Rows = append(items[i].Rows, &nodepb.HostRowRef{Id: int64(row.Id), InboundId: int64(row.InboundId), Host: row.Host})
		}
	}
	return &nodepb.HostGroupList{Items: items}
}

func HostGroupListFromProto(pb *nodepb.HostGroupList) []*entity.HostGroup {
	if pb == nil {
		return nil
	}
	out := make([]*entity.HostGroup, len(pb.Items))
	for i, g := range pb.Items {
		if g == nil {
			continue
		}
		var ids []int
		if len(g.InboundIds) > 0 {
			ids = make([]int, len(g.InboundIds))
			for j, id := range g.InboundIds {
				ids[j] = int(id)
			}
		}
		out[i] = &entity.HostGroup{
			GroupId:                g.GroupId,
			InboundIds:             ids,
			Hosts:                  cloneStringsOrNil(g.Hosts),
			SortOrder:              int(g.SortOrder),
			Remark:                 g.Remark,
			ServerDescription:      g.ServerDescription,
			IsDisabled:             g.IsDisabled,
			IsHidden:               g.IsHidden,
			Tags:                   cloneStringsOrNil(g.Tags),
			Port:                   int(g.Port),
			Security:               g.Security,
			Sni:                    g.Sni,
			Snis:                   cloneStringsOrNil(g.Snis),
			SniSharedRandom:        g.SniSharedRandom,
			HostHeader:             g.HostHeader,
			Path:                   g.Path,
			Alpn:                   cloneStringsOrNil(g.Alpn),
			Fingerprint:            g.Fingerprint,
			CipherSuites:           g.CipherSuites,
			OverrideSniFromAddress: g.OverrideSniFromAddress,
			KeepSniBlank:           g.KeepSniBlank,
			PinnedPeerCertSha256:   cloneStringsOrNil(g.PinnedPeerCertSha256),
			VerifyPeerCertByName:   g.VerifyPeerCertByName,
			AllowInsecure:          g.AllowInsecure,
			EchConfigList:          g.EchConfigList,
			MuxParams:              g.MuxParams,
			SockoptParams:          g.SockoptParams,
			FinalMask:              g.FinalMask,
			VlessRoute:             g.VlessRoute,
			ExcludeFromSubTypes:    cloneStringsOrNil(g.ExcludeFromSubTypes),
			NodeGuids:              cloneStringsOrNil(g.NodeGuids),
			MihomoIpVersion:        g.MihomoIpVersion,
			MihomoX25519:           g.MihomoX25519,
			ShuffleHost:            g.ShuffleHost,
			RandomCount:            int(g.RandomCount),
		}
		for _, row := range g.Rows {
			out[i].Rows = append(out[i].Rows, entity.HostRowRef{Id: int(row.GetId()), InboundId: int(row.GetInboundId()), Host: row.GetHost()})
		}
	}
	return out
}

func cloneStringsOrNil(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

func NodeOnlineReportToProto(r *xray.NodeOnlineReport) *nodepb.NodeOnlineReport {
	if r == nil {
		return nil
	}
	out := &nodepb.NodeOnlineReport{HostsPresent: r.Hosts != nil}
	if len(r.Hosts) > 0 {
		out.Hosts = make(map[string]*nodepb.NodeOnlineHost, len(r.Hosts))
		for k, h := range r.Hosts {
			out.Hosts[k] = &nodepb.NodeOnlineHost{
				AgeMs:         h.AgeMs,
				Emails:        append([]string(nil), h.Emails...),
				EmailsPresent: h.Emails != nil,
				Active:        append([]string(nil), h.Active...),
				ActivePresent: h.Active != nil,
				Coverage:      h.Coverage,
			}
		}
	}
	return out
}

func NodeOnlineReportFromProto(pb *nodepb.NodeOnlineReport) *xray.NodeOnlineReport {
	if pb == nil {
		return nil
	}
	out := &xray.NodeOnlineReport{}
	if pb.HostsPresent || len(pb.Hosts) > 0 {
		out.Hosts = make(map[string]xray.NodeOnlineHost, len(pb.Hosts))
		for k, h := range pb.Hosts {
			if h == nil {
				continue
			}
			host := xray.NodeOnlineHost{
				AgeMs:    h.AgeMs,
				Coverage: h.Coverage,
			}
			if h.EmailsPresent || len(h.Emails) > 0 {
				host.Emails = make([]string, len(h.Emails))
				copy(host.Emails, h.Emails)
			}
			if h.ActivePresent || len(h.Active) > 0 {
				host.Active = make([]string, len(h.Active))
				copy(host.Active, h.Active)
			}
			out.Hosts[k] = host
		}
	}
	return out
}

func MovePeerIdentityToProto(p InboundMovePeerIdentity) *nodepb.InboundMovePeerIdentity {
	return &nodepb.InboundMovePeerIdentity{
		Version:     int32(p.Version),
		Guid:        p.GUID,
		Incarnation: p.Incarnation,
	}
}

func MovePeerIdentityFromProto(pb *nodepb.InboundMovePeerIdentity) InboundMovePeerIdentity {
	if pb == nil {
		return InboundMovePeerIdentity{}
	}
	return InboundMovePeerIdentity{
		Version:     int(pb.Version),
		GUID:        pb.Guid,
		Incarnation: pb.Incarnation,
	}
}

func MovePeerRequestToProto(req InboundMovePeerRequest) *nodepb.InboundMovePeerRequest {
	out := &nodepb.InboundMovePeerRequest{
		Peer:                   MovePeerIdentityToProto(req.Peer),
		CoordinatorGuid:        req.CoordinatorGUID,
		CoordinatorIncarnation: req.CoordinatorIncarnation,
		OperationId:            req.OperationID,
		Epoch:                  req.Epoch,
		InboundId:              int64(req.InboundID),
		Role:                   req.Role,
		Resource:               req.Resource,
		SnapshotDigest:         req.SnapshotDigest,
		KeepDisabled:           req.KeepDisabled,
		Step:                   req.Step,
		RequestDigest:          req.RequestDigest,
		Stage:                  append([]byte(nil), req.Stage...),
		ExpectedLocalId:        int64(req.ExpectedLocalID),
		RecoverRuntime:         req.RecoverRuntime,
		AllowUnreservedAbort:   req.AllowUnreservedAbort,
	}
	if req.Rebind != nil {
		required := make([]string, len(req.Rebind.Required))
		for i, s := range req.Rebind.Required {
			required[i] = string(s)
		}
		out.Rebind = &nodepb.InboundMoveRebindProof{
			PreviousCoordinator: req.Rebind.PreviousCoordinator,
			PreviousParticipant: req.Rebind.PreviousParticipant,
			Reserved:            req.Rebind.Reserved,
			Required:            required,
			Pending:             string(req.Rebind.Pending),
			Aborting:            req.Rebind.Aborting,
			SourceDigest:        req.Rebind.SourceDigest,
			DestinationDigest:   req.Rebind.DestinationDigest,
			Unstarted:           req.Rebind.Unstarted,
		}
	}
	return out
}

func MovePeerRequestFromProto(pb *nodepb.InboundMovePeerRequest) InboundMovePeerRequest {
	if pb == nil {
		return InboundMovePeerRequest{}
	}
	out := InboundMovePeerRequest{
		Peer:                   MovePeerIdentityFromProto(pb.Peer),
		CoordinatorGUID:        pb.CoordinatorGuid,
		CoordinatorIncarnation: pb.CoordinatorIncarnation,
		OperationID:            pb.OperationId,
		Epoch:                  pb.Epoch,
		InboundID:              int(pb.InboundId),
		Role:                   pb.Role,
		Resource:               pb.Resource,
		SnapshotDigest:         pb.SnapshotDigest,
		KeepDisabled:           pb.KeepDisabled,
		Step:                   pb.Step,
		RequestDigest:          pb.RequestDigest,
		ExpectedLocalID:        int(pb.ExpectedLocalId),
		RecoverRuntime:         pb.RecoverRuntime,
		AllowUnreservedAbort:   pb.AllowUnreservedAbort,
	}
	if len(pb.Stage) > 0 {
		out.Stage = append(json.RawMessage(nil), pb.Stage...)
	}
	if pb.Rebind != nil {
		var required []inboundmove.Step
		if len(pb.Rebind.Required) > 0 {
			required = make([]inboundmove.Step, len(pb.Rebind.Required))
			for i, s := range pb.Rebind.Required {
				required[i] = inboundmove.Step(s)
			}
		}
		out.Rebind = &inboundmove.RebindProof{
			PreviousCoordinator: pb.Rebind.PreviousCoordinator,
			PreviousParticipant: pb.Rebind.PreviousParticipant,
			Reserved:            pb.Rebind.Reserved,
			Required:            required,
			Pending:             inboundmove.Step(pb.Rebind.Pending),
			Aborting:            pb.Rebind.Aborting,
			SourceDigest:        pb.Rebind.SourceDigest,
			DestinationDigest:   pb.Rebind.DestinationDigest,
			Unstarted:           pb.Rebind.Unstarted,
		}
	}
	return out
}

func MovePeerStatusToProto(s InboundMovePeerStatus) *nodepb.InboundMovePeerStatus {
	return &nodepb.InboundMovePeerStatus{
		Peer:           MovePeerIdentityToProto(s.Peer),
		OperationId:    s.OperationID,
		Epoch:          s.Epoch,
		InboundId:      int64(s.InboundID),
		Role:           s.Role,
		Resource:       s.Resource,
		SnapshotDigest: s.SnapshotDigest,
		KeepDisabled:   s.KeepDisabled,
		Step:           s.Step,
		RequestDigest:  s.RequestDigest,
		EvidenceDigest: s.EvidenceDigest,
		Active:         s.Active,
		LocalInboundId: int64(s.LocalInboundID),
	}
}

func MovePeerStatusFromProto(pb *nodepb.InboundMovePeerStatus) InboundMovePeerStatus {
	if pb == nil {
		return InboundMovePeerStatus{}
	}
	return InboundMovePeerStatus{
		Peer:           MovePeerIdentityFromProto(pb.Peer),
		OperationID:    pb.OperationId,
		Epoch:          pb.Epoch,
		InboundID:      int(pb.InboundId),
		Role:           pb.Role,
		Resource:       pb.Resource,
		SnapshotDigest: pb.SnapshotDigest,
		KeepDisabled:   pb.KeepDisabled,
		Step:           pb.Step,
		RequestDigest:  pb.RequestDigest,
		EvidenceDigest: pb.EvidenceDigest,
		Active:         pb.Active,
		LocalInboundID: int(pb.LocalInboundId),
	}
}

func MovePeerRecoveryRequestToProto(req InboundMovePeerRecoveryRequest) *nodepb.InboundMovePeerRecoveryRequest {
	return &nodepb.InboundMovePeerRecoveryRequest{
		Peer:            MovePeerIdentityToProto(req.Peer),
		CoordinatorGuid: req.CoordinatorGUID,
		InboundId:       int64(req.InboundID),
	}
}

func MovePeerRecoveryRequestFromProto(pb *nodepb.InboundMovePeerRecoveryRequest) InboundMovePeerRecoveryRequest {
	if pb == nil {
		return InboundMovePeerRecoveryRequest{}
	}
	return InboundMovePeerRecoveryRequest{
		Peer:            MovePeerIdentityFromProto(pb.Peer),
		CoordinatorGUID: pb.CoordinatorGuid,
		InboundID:       int(pb.InboundId),
	}
}

func MovePeerRecoveryStatusToProto(s InboundMovePeerRecoveryStatus) *nodepb.InboundMovePeerRecoveryStatus {
	return &nodepb.InboundMovePeerRecoveryStatus{
		Peer: MovePeerIdentityToProto(s.Peer),
		Evidence: &nodepb.InboundMovePeerRecoveryEvidence{
			CoordinatorGuid:        s.Evidence.CoordinatorGUID,
			CoordinatorIncarnation: s.Evidence.CoordinatorIncarnation,
			ParticipantIncarnation: s.Evidence.ParticipantIncarnation,
			InboundId:              int64(s.Evidence.InboundID),
			HighWaterEpoch:         s.Evidence.HighWaterEpoch,
			OperationId:            s.Evidence.OperationID,
			Role:                   s.Evidence.Role,
			Resource:               s.Evidence.Resource,
			SnapshotDigest:         s.Evidence.SnapshotDigest,
			KeepDisabled:           s.Evidence.KeepDisabled,
			Active:                 s.Evidence.Active,
			RecoveryRequired:       s.Evidence.RecoveryRequired,
		},
	}
}

func MovePeerRecoveryStatusFromProto(pb *nodepb.InboundMovePeerRecoveryStatus) InboundMovePeerRecoveryStatus {
	if pb == nil {
		return InboundMovePeerRecoveryStatus{}
	}
	out := InboundMovePeerRecoveryStatus{Peer: MovePeerIdentityFromProto(pb.Peer)}
	if pb.Evidence != nil {
		out.Evidence = inboundmove.PeerRecoveryEvidence{
			CoordinatorGUID:        pb.Evidence.CoordinatorGuid,
			CoordinatorIncarnation: pb.Evidence.CoordinatorIncarnation,
			ParticipantIncarnation: pb.Evidence.ParticipantIncarnation,
			InboundID:              int(pb.Evidence.InboundId),
			HighWaterEpoch:         pb.Evidence.HighWaterEpoch,
			OperationID:            pb.Evidence.OperationId,
			Role:                   pb.Evidence.Role,
			Resource:               pb.Evidence.Resource,
			SnapshotDigest:         pb.Evidence.SnapshotDigest,
			KeepDisabled:           pb.Evidence.KeepDisabled,
			Active:                 pb.Evidence.Active,
			RecoveryRequired:       pb.Evidence.RecoveryRequired,
		}
	}
	return out
}

func IntsToInt64s(in []int) []int64 {
	if in == nil {
		return nil
	}
	out := make([]int64, len(in))
	for i, v := range in {
		out[i] = int64(v)
	}
	return out
}

func Int64sToInts(in []int64) []int {
	if in == nil {
		return nil
	}
	out := make([]int, len(in))
	for i, v := range in {
		out[i] = int(v)
	}
	return out
}
