package service

import (
	"math"
	"slices"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// ServerStatusToProto encodes a sampled server Status into its typed wire contract.
func ServerStatusToProto(s *Status) *nodepb.ServerStatus {
	if s == nil {
		return nil
	}
	pb := &nodepb.ServerStatus{
		ResourceScope:       s.ResourceScope,
		Cpu:                 s.Cpu,
		CpuCores:            int32(s.CpuCores),
		LogicalPro:          int32(s.LogicalPro),
		CpuSpeedMhz:         s.CpuSpeedMhz,
		MemCurrent:          s.Mem.Current,
		MemTotal:            s.Mem.Total,
		SwapCurrent:         s.Swap.Current,
		SwapTotal:           s.Swap.Total,
		DiskCurrent:         s.Disk.Current,
		DiskTotal:           s.Disk.Total,
		DiskIoRead:          s.DiskIO.Read,
		DiskIoWrite:         s.DiskIO.Write,
		DiskTrafficRead:     s.DiskTraffic.Read,
		DiskTrafficWrite:    s.DiskTraffic.Write,
		XrayState:           string(s.Xray.State),
		XrayErrorMsg:        s.Xray.ErrorMsg,
		XrayVersion:         s.Xray.Version,
		AmneziawgConfigured: s.AmneziaWG.Configured,
		AmneziawgRunning:    s.AmneziaWG.Running,
		PanelVersion:        s.PanelVersion,
		UpdateChannel:       s.UpdateChannel,
		PanelGuid:           s.PanelGuid,
		Uptime:              s.Uptime,
		TcpCount:            int32(s.TcpCount),
		UdpCount:            int32(s.UdpCount),
		NetIoUp:             s.NetIO.Up,
		NetIoDown:           s.NetIO.Down,
		NetIoPktUp:          s.NetIO.PktUp,
		NetIoPktDown:        s.NetIO.PktDown,
		NetTrafficSent:      s.NetTraffic.Sent,
		NetTrafficRecv:      s.NetTraffic.Recv,
		NetTrafficPktSent:   s.NetTraffic.PktSent,
		NetTrafficPktRecv:   s.NetTraffic.PktRecv,
		PublicIpV4:          s.PublicIP.IPv4,
		PublicIpV6:          s.PublicIP.IPv6,
		AppStatsThreads:     s.AppStats.Threads,
		AppStatsMem:         s.AppStats.Mem,
		AppStatsUptime:      s.AppStats.Uptime,
	}
	if s.NetworkInterface != nil {
		pb.NetworkInterface = &nodepb.NetworkTrafficSelection{
			Mode:      s.NetworkInterface.Mode,
			Name:      s.NetworkInterface.Name,
			Available: s.NetworkInterface.Available,
			Error:     s.NetworkInterface.Error,
		}
	}
	if len(s.UnavailableMetrics) > 0 {
		pb.UnavailableMetrics = append([]string(nil), s.UnavailableMetrics...)
	}
	if s.SampleAgeMillis != nil {
		v := *s.SampleAgeMillis
		pb.SampleAgeMillis = &v
	}
	if s.Mem.Available != nil {
		v := *s.Mem.Available
		pb.MemAvailable = &v
	}
	if len(s.Loads) > 0 {
		pb.Loads = append([]float64(nil), s.Loads...)
	}
	return pb
}

// ServerStatusFromProto decodes a typed ServerStatus wire message back into Status.
func ServerStatusFromProto(pb *nodepb.ServerStatus) *Status {
	if pb == nil {
		return nil
	}
	s := &Status{
		ResourceScope: pb.ResourceScope,
		Cpu:           pb.Cpu,
		CpuCores:      int(pb.CpuCores),
		LogicalPro:    int(pb.LogicalPro),
		CpuSpeedMhz:   pb.CpuSpeedMhz,
		PanelVersion:  pb.PanelVersion,
		UpdateChannel: pb.UpdateChannel,
		PanelGuid:     pb.PanelGuid,
		Uptime:        pb.Uptime,
		TcpCount:      int(pb.TcpCount),
		UdpCount:      int(pb.UdpCount),
	}
	s.Mem.Current = pb.MemCurrent
	s.Mem.Total = pb.MemTotal
	if pb.MemAvailable != nil {
		v := *pb.MemAvailable
		s.Mem.Available = &v
	}
	s.Swap.Current = pb.SwapCurrent
	s.Swap.Total = pb.SwapTotal
	s.Disk.Current = pb.DiskCurrent
	s.Disk.Total = pb.DiskTotal
	s.DiskIO.Read = pb.DiskIoRead
	s.DiskIO.Write = pb.DiskIoWrite
	s.DiskTraffic.Read = pb.DiskTrafficRead
	s.DiskTraffic.Write = pb.DiskTrafficWrite
	s.Xray.State = ProcessState(pb.XrayState)
	s.Xray.ErrorMsg = pb.XrayErrorMsg
	s.Xray.Version = pb.XrayVersion
	s.AmneziaWG.Configured = pb.AmneziawgConfigured
	s.AmneziaWG.Running = pb.AmneziawgRunning
	s.NetIO.Up = pb.NetIoUp
	s.NetIO.Down = pb.NetIoDown
	s.NetIO.PktUp = pb.NetIoPktUp
	s.NetIO.PktDown = pb.NetIoPktDown
	s.NetTraffic.Sent = pb.NetTrafficSent
	s.NetTraffic.Recv = pb.NetTrafficRecv
	s.NetTraffic.PktSent = pb.NetTrafficPktSent
	s.NetTraffic.PktRecv = pb.NetTrafficPktRecv
	s.PublicIP.IPv4 = pb.PublicIpV4
	s.PublicIP.IPv6 = pb.PublicIpV6
	s.AppStats.Threads = pb.AppStatsThreads
	s.AppStats.Mem = pb.AppStatsMem
	s.AppStats.Uptime = pb.AppStatsUptime
	if pb.NetworkInterface != nil {
		s.NetworkInterface = &NetworkTrafficSelection{
			Mode:      pb.NetworkInterface.Mode,
			Name:      pb.NetworkInterface.Name,
			Available: pb.NetworkInterface.Available,
			Error:     pb.NetworkInterface.Error,
		}
	}
	if len(pb.UnavailableMetrics) > 0 {
		s.UnavailableMetrics = append([]string(nil), pb.UnavailableMetrics...)
	}
	if pb.SampleAgeMillis != nil {
		v := *pb.SampleAgeMillis
		s.SampleAgeMillis = &v
	}
	if len(pb.Loads) > 0 {
		s.Loads = append([]float64(nil), pb.Loads...)
	}
	return s
}

func serverStatusTelemetryFromProto(pb *nodepb.ServerStatus, received time.Time) *model.NodeTelemetry {
	unavailable := pb.UnavailableMetrics
	metricFloat := func(v float64, key string) *float64 {
		if slices.Contains(unavailable, key) || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil
		}
		out := v
		return &out
	}
	metricInt := func(v int32, key string) *int {
		if slices.Contains(unavailable, key) || v < 0 {
			return nil
		}
		out := int(v)
		return &out
	}
	metricUint64 := func(v uint64, key string) *uint64 {
		if slices.Contains(unavailable, key) {
			return nil
		}
		out := v
		return &out
	}
	loadAt := func(idx int) *float64 {
		if idx >= len(pb.Loads) {
			return nil
		}
		return metricFloat(pb.Loads[idx], "loads")
	}

	age := int64(0)
	if pb.SampleAgeMillis != nil {
		age = min(max(0, *pb.SampleAgeMillis), nodeTelemetryFreshness.Milliseconds())
	}
	var memAvail *uint64
	if !slices.Contains(unavailable, "mem") && pb.MemAvailable != nil {
		v := *pb.MemAvailable
		memAvail = &v
	}
	sample := &model.NodeTelemetry{
		SampledAt:         received.UnixMilli() - age,
		ResourceScope:     pb.ResourceScope,
		CpuPct:            metricFloat(pb.Cpu, "cpu"),
		PhysicalCores:     metricInt(pb.CpuCores, "cpuCores"),
		LogicalCores:      metricInt(pb.LogicalPro, "logicalPro"),
		MemUsedBytes:      metricUint64(pb.MemCurrent, "mem"),
		MemTotalBytes:     metricUint64(pb.MemTotal, "mem"),
		MemAvailableBytes: memAvail,
		TCPCount:          metricInt(pb.TcpCount, "tcpCount"),
		UDPCount:          metricInt(pb.UdpCount, "udpCount"),
		Load1:             loadAt(0),
		Load5:             loadAt(1),
		Load15:            loadAt(2),
		UptimeSecs:        metricUint64(pb.Uptime, "uptime"),
		NetUp:             metricUint64(pb.NetIoUp, "netUp"),
		NetDown:           metricUint64(pb.NetIoDown, "netDown"),
	}
	if sample.CpuPct != nil && *sample.CpuPct > 100 {
		sample.CpuPct = nil
	}
	if sample.ResourceScope != "" || (sample.PhysicalCores != nil && *sample.PhysicalCores == 0) {
		sample.PhysicalCores = nil
	}
	if sample.LogicalCores != nil && *sample.LogicalCores == 0 {
		sample.LogicalCores = nil
	}
	if sample.MemTotalBytes == nil || *sample.MemTotalBytes == 0 ||
		sample.MemUsedBytes == nil || *sample.MemUsedBytes > *sample.MemTotalBytes {
		sample.MemUsedBytes, sample.MemTotalBytes, sample.MemAvailableBytes = nil, nil, nil
	} else if sample.MemAvailableBytes != nil && *sample.MemAvailableBytes > *sample.MemTotalBytes {
		sample.MemAvailableBytes = nil
	}
	return sample
}
