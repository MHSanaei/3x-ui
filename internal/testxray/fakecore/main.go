package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
)

type statsServer struct {
	statsService.UnimplementedStatsServiceServer
	started time.Time
}

func (s *statsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: uint32(time.Since(s.started).Seconds())}, nil
}

func (s *statsServer) QueryStats(context.Context, *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	return &statsService.QueryStatsResponse{}, nil
}

type fakeConfig struct {
	API *struct {
		Tag string `json:"tag"`
	} `json:"api"`
	Inbounds []struct {
		Tag            string          `json:"tag"`
		Listen         json.RawMessage `json:"listen"`
		Port           int             `json:"port"`
		Protocol       string          `json:"protocol"`
		Settings       json.RawMessage `json:"settings"`
		StreamSettings json.RawMessage `json:"streamSettings"`
	} `json:"inbounds"`
}

func main() {
	cfgPath := flag.String("c", "", "config path")
	flag.Parse()
	if *cfgPath == "" {
		os.Exit(2)
	}
	if ms, _ := strconv.Atoi(os.Getenv("TESTXRAY_EXIT_AFTER_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
		os.Exit(23)
	}
	if ms, _ := strconv.Atoi(os.Getenv("TESTXRAY_DELAY_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}

	raw, err := os.ReadFile(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(23)
	}
	var cfg fakeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(23)
	}

	apiTag := "api"
	if cfg.API != nil && cfg.API.Tag != "" {
		apiTag = cfg.API.Tag
	}
	skipTag := os.Getenv("TESTXRAY_SKIP_LISTENER_TAG")
	noAPI := os.Getenv("TESTXRAY_NO_API") == "1"

	boundTCP := map[string]struct{}{}
	boundUDP := map[string]struct{}{}
	var closers []func()
	defer func() {
		for _, closeFn := range closers {
			closeFn()
		}
	}()

	for _, ib := range cfg.Inbounds {
		if skipTag != "" && ib.Tag == skipTag {
			continue
		}
		var listen string
		if len(ib.Listen) > 0 {
			_ = json.Unmarshal(ib.Listen, &listen)
		}
		if strings.HasPrefix(listen, "/") || strings.HasPrefix(listen, "@") {
			if strings.HasPrefix(listen, "/") {
				_ = os.Remove(listen)
			}
			ln, err := net.Listen("unix", listen)
			if err != nil {
				fmt.Fprintln(os.Stderr, "unix bind:", err)
				os.Exit(23)
			}
			closers = append(closers, func() { _ = ln.Close() })
			continue
		}
		if ib.Port <= 0 {
			continue
		}
		if ib.Tag == apiTag {
			if noAPI {
				continue
			}
			addr := listen
			if addr == "" {
				addr = "127.0.0.1"
			}
			hostPort := net.JoinHostPort(addr, strconv.Itoa(ib.Port))
			if _, ok := boundTCP[hostPort]; ok {
				continue
			}
			ln, err := net.Listen("tcp", hostPort)
			if err != nil {
				fmt.Fprintln(os.Stderr, "api bind:", err)
				os.Exit(23)
			}
			boundTCP[hostPort] = struct{}{}
			if fwd := os.Getenv("TESTXRAY_API_FORWARD_ADDR"); fwd != "" {
				go serveTCPForward(ln, fwd)
				closers = append(closers, func() { _ = ln.Close() })
				continue
			}
			srv := grpc.NewServer()
			statsService.RegisterStatsServiceServer(srv, &statsServer{started: time.Now()})
			go func() { _ = srv.Serve(ln) }()
			closers = append(closers, func() { srv.Stop() })
			continue
		}

		needTCP, needUDP := inboundProtoTransports(ib.Protocol, ib.Settings, ib.StreamSettings)
		hostPort := net.JoinHostPort(listen, strconv.Itoa(ib.Port))
		if needTCP {
			if _, ok := boundTCP[hostPort]; !ok {
				ln, err := net.Listen("tcp", hostPort)
				if err != nil {
					fmt.Fprintln(os.Stderr, "tcp bind:", err)
					os.Exit(23)
				}
				boundTCP[hostPort] = struct{}{}
				closers = append(closers, func() { _ = ln.Close() })
			}
		}
		if needUDP {
			if _, ok := boundUDP[hostPort]; !ok {
				pc, err := net.ListenPacket("udp", hostPort)
				if err != nil {
					fmt.Fprintln(os.Stderr, "udp bind:", err)
					os.Exit(23)
				}
				boundUDP[hostPort] = struct{}{}
				closers = append(closers, func() { _ = pc.Close() })
			}
		}
	}

	sigs := make(chan os.Signal, 2)
	if os.Getenv("TESTXRAY_IGNORE_SIGTERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
		signal.Notify(sigs, syscall.SIGINT)
	} else {
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	}
	<-sigs
}

func serveTCPForward(ln net.Listener, target string) {
	for {
		in, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			out, err := net.DialTimeout("tcp", target, 2*time.Second)
			if err != nil {
				return
			}
			defer out.Close()
			go func() {
				_, _ = io.Copy(out, c)
				_ = out.Close()
			}()
			_, _ = io.Copy(c, out)
		}(in)
	}
}

func inboundProtoTransports(protocol string, settingsRaw, streamRaw json.RawMessage) (tcp, udp bool) {
	switch strings.ToLower(protocol) {
	case "wireguard", "hysteria", "masque":
		return false, true
	case "socks", "mixed":
		tcp = true
		var s struct {
			UDP bool `json:"udp"`
		}
		if json.Unmarshal(settingsRaw, &s) == nil && s.UDP {
			udp = true
		}
		return tcp, udp
	case "dokodemo-door", "tunnel", "shadowsocks":
		var s struct {
			Network string `json:"network"`
		}
		if json.Unmarshal(settingsRaw, &s) == nil && s.Network != "" {
			netStr := strings.ToLower(s.Network)
			return strings.Contains(netStr, "tcp"), strings.Contains(netStr, "udp")
		}
		return true, false
	default:
		var st struct {
			Network string `json:"network"`
		}
		if json.Unmarshal(streamRaw, &st) == nil {
			switch strings.ToLower(st.Network) {
			case "kcp", "mkcp", "quic", "hysteria":
				return false, true
			}
		}
		return true, false
	}
}
